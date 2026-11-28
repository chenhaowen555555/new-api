package controller

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/model"
)

// Feishu (Lark) department -> group sync at OIDC login.
//
// It mirrors syncOAuthDingTalkUserGroup: look the person up in Casdoor, ask the
// organisation directory (here Feishu) for the person's primary department,
// build the department path ("A-B-C"), then move the user into the nearest
// ancestor group that has an enabled channel, or into NO_DEPT_GROUP.
//
// Required env: FEISHU_APP_ID, FEISHU_APP_SECRET, CASDOOR_CLIENT_ID,
// CASDOOR_CLIENT_SECRET (CASDOOR_ENDPOINT / CASDOOR_ORG optional). When the
// Feishu env is absent the function is a no-op, so the same image can run in
// environments that only use DingTalk.

// feishuAPIBase is a variable so tests can point it at an httptest server.
var feishuAPIBase = "https://open.feishu.cn"

const feishuRootDepartmentID = "0"

type feishuUserForGrouping struct {
	Name          string   `json:"name"`
	DepartmentIDs []string `json:"department_ids"`
	Orders        []struct {
		DepartmentID  string `json:"department_id"`
		IsPrimaryDept bool   `json:"is_primary_dept"`
	} `json:"orders"`
}

type feishuDeptForGrouping struct {
	Name         string `json:"name"`
	ParentDeptID string `json:"parent_department_id"`
}

var feishuTokenCache struct {
	sync.Mutex
	appID     string
	token     string
	expiresAt time.Time
}

func feishuTenantToken(ctx context.Context) (string, error) {
	appID := os.Getenv("FEISHU_APP_ID")
	appSecret := os.Getenv("FEISHU_APP_SECRET")
	feishuTokenCache.Lock()
	defer feishuTokenCache.Unlock()
	if feishuTokenCache.token != "" && feishuTokenCache.appID == appID && time.Now().Before(feishuTokenCache.expiresAt) {
		return feishuTokenCache.token, nil
	}
	var body struct {
		Code              int    `json:"code"`
		Msg               string `json:"msg"`
		TenantAccessToken string `json:"tenant_access_token"`
		Expire            int    `json:"expire"`
	}
	payload := map[string]string{"app_id": appID, "app_secret": appSecret}
	if err := httpJSON(ctx, http.MethodPost, feishuAPIBase+"/open-apis/auth/v3/tenant_access_token/internal", payload, &body); err != nil {
		return "", err
	}
	if body.Code != 0 || body.TenantAccessToken == "" {
		return "", fmt.Errorf("feishu tenant token: code=%d msg=%s", body.Code, body.Msg)
	}
	// Cache until one minute before Feishu says the token expires; very short
	// lifetimes are simply not cached.
	ttl := time.Duration(body.Expire)*time.Second - time.Minute
	feishuTokenCache.appID = appID
	feishuTokenCache.token = body.TenantAccessToken
	feishuTokenCache.expiresAt = time.Now().Add(ttl)
	return body.TenantAccessToken, nil
}

func feishuGet(ctx context.Context, path string, data any) error {
	token, err := feishuTenantToken(ctx)
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, feishuAPIBase+path, nil)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+token)
	res, err := (&http.Client{Timeout: 10 * time.Second}).Do(req)
	if err != nil {
		return err
	}
	defer res.Body.Close()
	var env struct {
		Code int             `json:"code"`
		Msg  string          `json:"msg"`
		Data json.RawMessage `json:"data"`
	}
	if err := json.NewDecoder(res.Body).Decode(&env); err != nil {
		return fmt.Errorf("feishu %s: http %d: %w", path, res.StatusCode, err)
	}
	if env.Code != 0 {
		return fmt.Errorf("feishu %s: code=%d msg=%s", path, env.Code, env.Msg)
	}
	if data == nil {
		return nil
	}
	return json.Unmarshal(env.Data, data)
}

func feishuUser(ctx context.Context, openID string) (feishuUserForGrouping, error) {
	var out struct {
		User feishuUserForGrouping `json:"user"`
	}
	path := "/open-apis/contact/v3/users/" + url.PathEscape(openID) + "?user_id_type=open_id&department_id_type=open_department_id"
	err := feishuGet(ctx, path, &out)
	return out.User, err
}

// primaryDeptForFeishu returns the user's primary department (open_department_id),
// or "" when the user has none (e.g. sits directly under the root department).
func primaryDeptForFeishu(u feishuUserForGrouping) string {
	for _, o := range u.Orders {
		if o.IsPrimaryDept && o.DepartmentID != "" && o.DepartmentID != feishuRootDepartmentID {
			return o.DepartmentID
		}
	}
	for _, id := range u.DepartmentIDs {
		if id != "" && id != feishuRootDepartmentID {
			return id
		}
	}
	return ""
}

// feishuDepartmentPath builds "Top-Mid-Leaf". It returns an error instead of a
// truncated path when any ancestor lookup fails, so a transient API error can
// never move someone into a wrong (too-general) group.
func feishuDepartmentPath(ctx context.Context, deptID string) (string, error) {
	parts := []string{}
	current := deptID
	for i := 0; current != "" && current != feishuRootDepartmentID; i++ {
		if i >= 20 {
			return "", fmt.Errorf("feishu department path too deep or cyclic at %s", current)
		}
		var out struct {
			Department feishuDeptForGrouping `json:"department"`
		}
		path := "/open-apis/contact/v3/departments/" + url.PathEscape(current) + "?department_id_type=open_department_id"
		if err := feishuGet(ctx, path, &out); err != nil {
			return "", err
		}
		if out.Department.Name != "" {
			parts = append([]string{out.Department.Name}, parts...)
		}
		current = out.Department.ParentDeptID
	}
	if len(parts) > 1 && parts[0] == "深圳市德兰明海新能源股份有限公司" {
		parts = parts[1:]
	}
	return strings.Join(parts, "-"), nil
}

func syncOAuthFeishuUserGroup(user *model.User, providerUserID string) {
	if user == nil || user.Id == 0 || !strings.HasPrefix(user.Username, "oidc_") {
		return
	}
	if os.Getenv("FEISHU_APP_ID") == "" || os.Getenv("FEISHU_APP_SECRET") == "" {
		return // Feishu grouping not configured in this environment
	}
	if os.Getenv("CASDOOR_CLIENT_ID") == "" || os.Getenv("CASDOOR_CLIENT_SECRET") == "" {
		common.SysLog("[OAuth-Feishu-Group] skipped: missing casdoor env")
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	warmFeishuRoster()

	casdoorUser, err := findCasdoorUserForGrouping(ctx, user.Username, providerUserID)
	if err != nil {
		common.SysLog("[OAuth-Feishu-Group] casdoor lookup failed: " + err.Error())
		return
	}
	openID := strings.TrimSpace(casdoorUser.Lark)
	if openID == "" {
		openID = strings.TrimSpace(casdoorUser.Properties["oauth_Lark_id"])
	}
	if openID == "" {
		// Created through another provider (e.g. DingTalk): find the person in
		// the Feishu directory by mobile number instead.
		id, err := feishuOpenIDByMobile(ctx, casdoorUser.Phone)
		if err != nil {
			common.SysLog("[OAuth-Feishu-Group] mobile lookup failed: " + err.Error())
			return
		}
		if id != "" {
			openID = id
			common.SysLog("[OAuth-Feishu-Group] no feishu binding in casdoor, matched feishu user by mobile for " + user.Username)
		}
	}
	if openID == "" {
		common.SysLog("[OAuth-Feishu-Group] skipped: user has no feishu binding in casdoor and no mobile match in feishu")
		return
	}
	fsUser, err := feishuUser(ctx, openID)
	if err != nil {
		common.SysLog("[OAuth-Feishu-Group] get user failed: " + err.Error())
		return
	}
	mainDept := primaryDeptForFeishu(fsUser)
	if mainDept == "" {
		common.SysLog("[OAuth-Feishu-Group] skipped: no department")
		return
	}
	leafPath, err := feishuDepartmentPath(ctx, mainDept)
	if err != nil || leafPath == "" {
		common.SysLog("[OAuth-Feishu-Group] dept path failed: " + fmt.Sprint(err))
		return
	}
	applyDepartmentGroupForGrouping(user, fsUser.Name, leafPath, "OAuth-Feishu-Group")
}

// applyDepartmentGroupForGrouping moves the user (and their tokens) into the
// nearest channel-backed group for leafPath, falling back to NO_DEPT_GROUP.
func applyDepartmentGroupForGrouping(user *model.User, displayName, leafPath, logTag string) {
	targetGroup := nearestChannelBackedGroupForPath(leafPath)
	if targetGroup == "" {
		targetGroup = os.Getenv("NO_DEPT_GROUP")
		if targetGroup == "" {
			targetGroup = "no_dept"
		}
	}
	updates := map[string]any{}
	if user.Group != targetGroup {
		updates["group"] = targetGroup
	}
	if displayName != "" && user.DisplayName != displayName {
		updates["display_name"] = displayName
	}
	if len(updates) == 0 {
		return
	}
	if err := model.DB.Model(&model.User{}).Where("id = ?", user.Id).Updates(updates).Error; err != nil {
		common.SysLog("[" + logTag + "] update user failed: " + err.Error())
		return
	}
	if groupValue, ok := updates["group"].(string); ok && groupValue != "" {
		_ = model.DB.Table("tokens").Where("user_id = ? AND deleted_at IS NULL", user.Id).Update("group", groupValue).Error
		user.Group = groupValue
	}
	if name, ok := updates["display_name"].(string); ok {
		user.DisplayName = name
	}
	common.SysLog(fmt.Sprintf("[%s] user %s -> group %s (leaf %s)", logTag, user.Username, user.Group, leafPath))
}
