package controller

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/model"
	"github.com/gin-gonic/gin"
	"github.com/glebarez/sqlite"
	"gorm.io/gorm"
)

const hrPrimaryValidResponse = `{"result":[{"userId":"bai-hao","fieldDataList":[{"fieldCode":"sys00-mainDeptId","fieldValueList":[{"value":"1062981704","label":"1062981704","itemIndex":0}]}]}]}`

func TestHRPrimaryDepartmentOverridesContactOrder(t *testing.T) {
	t.Setenv("DINGTALK_HR_PRIMARY_ENABLED", "true")
	t.Setenv("DINGTALK_AGENT_ID", "123456")
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/v1.0/hrm/rosters/lists/query" || r.URL.RawQuery != "" {
			t.Errorf("unexpected request: %s %s", r.Method, r.URL.Path)
		}
		if r.Header.Get("x-acs-dingtalk-access-token") != "test-token" || r.Header.Get("Content-Type") != "application/json" {
			t.Error("missing HR authentication/content-type headers")
		}
		var payload map[string]any
		if err := json.NewDecoder(r.Body).Decode(&payload); err != nil {
			t.Error(err)
		}
		want := map[string]any{"userIdList": []any{"bai-hao"}, "fieldFilterList": []any{"sys00-mainDeptId"}, "appAgentId": float64(123456)}
		if !reflect.DeepEqual(payload, want) {
			t.Errorf("payload = %#v, want %#v", payload, want)
		}
		_, _ = w.Write([]byte(`{"result":[{"userId":"bai-hao","fieldDataList":[{"fieldCode":"sys00-mainDeptId","fieldValueList":[{"value":"1062981704","label":"1062981704","itemIndex":0}]}]}]}`))
	}))
	defer server.Close()
	ding := &dingTalkGroupingClient{token: "test-token", expiresAt: time.Now().Add(time.Hour), httpClient: server.Client(), hrEndpoint: server.URL + "/v1.0/hrm/rosters/lists/query"}
	contact := dingTalkUserForGrouping{DeptIDs: []int64{573055653, 1062981704}, DeptOrderList: []map[string]any{
		{"dept_id": float64(573055653), "order": float64(1)},
		{"dept_id": float64(1062981704), "order": float64(100)},
	}}
	got, err := ding.primaryDepartmentID(context.Background(), "bai-hao", contact)
	if err != nil || got != 1062981704 {
		t.Fatalf("HR primary = %d, %v; want 1062981704 (AI应用中心-AGI部), not 软件研发本部", got, err)
	}
}

type oauthGroupingTransport func(*http.Request) (*http.Response, error)

func (f oauthGroupingTransport) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

// Route every external request into httptest: these tests cannot reach DingTalk.
func groupingTestServer(t *testing.T, handler http.HandlerFunc) {
	t.Helper()
	server := httptest.NewServer(handler)
	t.Cleanup(server.Close)
	target, err := url.Parse(server.URL)
	if err != nil {
		t.Fatal(err)
	}
	original := http.DefaultTransport
	transport := &http.Transport{}
	t.Cleanup(transport.CloseIdleConnections)
	http.DefaultTransport = oauthGroupingTransport(func(req *http.Request) (*http.Response, error) {
		copy := req.Clone(req.Context())
		copy.URL.Scheme, copy.URL.Host = target.Scheme, target.Host
		return transport.RoundTrip(copy)
	})
	t.Cleanup(func() { http.DefaultTransport = original })
	for _, key := range []string{"DINGTALK_APP_KEY", "DINGTALK_APP_SECRET", "CASDOOR_CLIENT_ID", "CASDOOR_CLIENT_SECRET"} {
		t.Setenv(key, "test-only")
	}
	t.Setenv("CASDOOR_ENDPOINT", server.URL)
	t.Setenv("DINGTALK_HR_PRIMARY_ENABLED", "true")
	t.Setenv("DINGTALK_AGENT_ID", "123456")
}

func groupingTestDB(t *testing.T) *model.User {
	t.Helper()
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{})
	if err != nil {
		t.Fatal(err)
	}
	connection, err := db.DB()
	if err != nil {
		t.Fatal(err)
	}
	connection.SetMaxOpenConns(1)
	t.Cleanup(func() { _ = connection.Close() })
	original := model.DB
	model.DB = db
	t.Cleanup(func() { model.DB = original })
	for _, statement := range []string{
		`CREATE TABLE users (id INTEGER PRIMARY KEY, username TEXT, display_name TEXT, "group" TEXT, deleted_at DATETIME)`,
		`CREATE TABLE tokens (id INTEGER PRIMARY KEY, user_id INTEGER, "group" TEXT, deleted_at DATETIME)`,
		`CREATE TABLE channels (id INTEGER PRIMARY KEY, status INTEGER, "group" TEXT)`,
		`INSERT INTO users VALUES (1, 'oidc_bai-hao', 'Original name', 'original', NULL)`,
		`INSERT INTO tokens VALUES (1, 1, 'original', NULL), (2, 1, 'deleted-original', '2026-01-01'), (3, 2, 'other-user', NULL)`,
		`INSERT INTO channels VALUES (1, 1, 'AI应用中心'), (2, 2, 'AI应用中心-AGI部'), (3, 1, '软件研发本部')`,
	} {
		if err := db.Exec(statement).Error; err != nil {
			t.Fatal(err)
		}
	}
	return &model.User{Id: 1, Username: "oidc_bai-hao", DisplayName: "Original name", Group: "original"}
}

func groupingSnapshot(t *testing.T) string {
	t.Helper()
	var rows []map[string]any
	if err := model.DB.Raw(`SELECT id, username, display_name, "group", deleted_at FROM users ORDER BY id`).Scan(&rows).Error; err != nil {
		t.Fatal(err)
	}
	var tokens []map[string]any
	if err := model.DB.Raw(`SELECT * FROM tokens ORDER BY id`).Scan(&tokens).Error; err != nil {
		t.Fatal(err)
	}
	encoded, err := json.Marshal([]any{rows, tokens})
	if err != nil {
		t.Fatal(err)
	}
	return string(encoded)
}

func groupingLoginHandler(t *testing.T, hrBody string, hrStatus int, deptFailure bool, hrCalls *int) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/api/get-users":
			_, _ = w.Write([]byte(`{"status":"ok","data":[{"id":"provider-id","name":"bai-hao","properties":{"dingtalk_userid":"bai-hao"}}]}`))
		case "/gettoken":
			_, _ = w.Write([]byte(`{"errcode":0,"access_token":"test-token"}`))
		case "/topapi/v2/user/get":
			_, _ = w.Write([]byte(`{"errcode":0,"result":{"name":"BAI HAO","dept_id_list":[573055653,1062981704],"dept_order_list":[{"dept_id":573055653,"order":1},{"dept_id":1062981704,"order":100}]}}`))
		case "/v1.0/hrm/rosters/lists/query":
			*hrCalls++
			w.WriteHeader(hrStatus)
			_, _ = w.Write([]byte(hrBody))
		case "/topapi/v2/department/get":
			var payload struct {
				ID int64 `json:"dept_id"`
			}
			if err := json.NewDecoder(r.Body).Decode(&payload); err != nil {
				t.Error(err)
			}
			var name string
			var parent int64
			switch payload.ID {
			case 1062981704:
				name, parent = "AGI部", 100
			case 100:
				if deptFailure {
					_, _ = w.Write([]byte(`{"errcode":500,"errmsg":"SECRET-UPSTREAM-BODY"}`))
					return
				}
				name, parent = "AI应用中心", 1
			case 573055653:
				name, parent = "软件研发本部", 1
			case 1:
				name, parent = "深圳市德兰明海新能源股份有限公司", 0
			default:
				t.Errorf("unexpected department %d", payload.ID)
			}
			_, _ = fmt.Fprintf(w, `{"errcode":0,"result":{"name":%q,"parent_id":%d}}`, name, parent)
		default:
			t.Errorf("unexpected request path %s", r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
		}
	}
}

func TestHRPrimaryLoginUsesNearestEnabledAncestor(t *testing.T) {
	user := groupingTestDB(t)
	hrCalls := 0
	groupingTestServer(t, groupingLoginHandler(t, hrPrimaryValidResponse, 200, false, &hrCalls))
	syncOAuthDingTalkUserGroup(user, "provider-id")
	if user.Group != "AI应用中心" || user.DisplayName != "BAI HAO" || hrCalls != 1 {
		t.Fatalf("user = %+v; HR calls = %d", user, hrCalls)
	}
	var groups []string
	if err := model.DB.Table("tokens").Order("id").Pluck("group", &groups).Error; err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(groups, []string{"AI应用中心", "deleted-original", "other-user"}) {
		t.Fatalf("token groups = %v", groups)
	}
}

func TestHRPrimaryLoginFailuresPreserveUserAndTokens(t *testing.T) {
	cases := []struct {
		name, body, agentID string
		status              int
		deptFailure         bool
	}{
		{"permission", `{"code":"Forbidden","message":"SECRET-UPSTREAM-BODY"}`, "123456", 403, false},
		{"permission in HTTP 200", `{"code":"Forbidden","message":"SECRET-UPSTREAM-BODY"}`, "123456", 200, false},
		{"empty result", `{"result":[]}`, "123456", 200, false},
		{"missing result", `{}`, "123456", 200, false},
		{"missing field", `{"result":[{"userId":"bai-hao","fieldDataList":[]}]}`, "123456", 200, false},
		{"wrong user", strings.ReplaceAll(hrPrimaryValidResponse, "bai-hao", "someone-else"), "123456", 200, false},
		{"empty value", strings.ReplaceAll(hrPrimaryValidResponse, `"value":"1062981704"`, `"value":""`), "123456", 200, false},
		{"ambiguous", `{"result":[{"userId":"bai-hao","fieldDataList":[{"fieldCode":"sys00-mainDeptId","fieldValueList":[{"value":"1062981704"},{"value":"573055653"}]}]}]}`, "123456", 200, false},
		{"malformed", `{`, "123456", 200, false},
		{"nonmember", strings.ReplaceAll(hrPrimaryValidResponse, "1062981704", "999"), "123456", 200, false},
		{"missing agent", hrPrimaryValidResponse, "", 200, false},
		{"bad agent", hrPrimaryValidResponse, "invalid", 200, false},
		{"incomplete path", hrPrimaryValidResponse, "123456", 200, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			user := groupingTestDB(t)
			beforeUser, beforeDB := *user, groupingSnapshot(t)
			hrCalls := 0
			groupingTestServer(t, groupingLoginHandler(t, tc.body, tc.status, tc.deptFailure, &hrCalls))
			t.Setenv("DINGTALK_AGENT_ID", tc.agentID)
			syncOAuthDingTalkUserGroup(user, "provider-id")
			if !reflect.DeepEqual(beforeUser, *user) || beforeDB != groupingSnapshot(t) {
				t.Fatalf("failed lookup mutated user/group/tokens: user=%+v; db=%s", user, groupingSnapshot(t))
			}
		})
	}
}

func TestHRPrimaryDisabledRetainsLegacyGrouping(t *testing.T) {
	for _, flag := range []string{"", "false"} {
		t.Run("flag="+flag, func(t *testing.T) {
			user := groupingTestDB(t)
			hrCalls := 0
			groupingTestServer(t, groupingLoginHandler(t, `must not query HR`, 500, false, &hrCalls))
			t.Setenv("DINGTALK_HR_PRIMARY_ENABLED", flag)
			t.Setenv("DINGTALK_AGENT_ID", "")
			syncOAuthDingTalkUserGroup(user, "provider-id")
			if user.Group != "软件研发本部" || hrCalls != 0 {
				t.Fatalf("user=%+v, HR calls=%d", user, hrCalls)
			}
		})
	}
}

func TestDingTalkDepartmentPathRequiresCompleteRootedPath(t *testing.T) {
	cases := []struct {
		name        string
		start       int64
		departments map[int64]dingTalkDeptForGrouping
		want        string
		wantErr     bool
	}{
		{"root parent zero", 1, map[int64]dingTalkDeptForGrouping{1: {Name: "Company", ParentID: 0}}, "Company", false},
		{"root self parent", 1, map[int64]dingTalkDeptForGrouping{1: {Name: "Company", ParentID: 1}}, "Company", false},
		{"company prefix omitted", 3, map[int64]dingTalkDeptForGrouping{3: {Name: "AGI部", ParentID: 2}, 2: {Name: "AI应用中心", ParentID: 1}, 1: {Name: "深圳市德兰明海新能源股份有限公司", ParentID: 0}}, "AI应用中心-AGI部", false},
		{"root lookup failure", 3, map[int64]dingTalkDeptForGrouping{3: {Name: "AGI部", ParentID: 1}}, "", true},
		{"intermediate lookup failure", 3, map[int64]dingTalkDeptForGrouping{3: {Name: "AGI部", ParentID: 2}}, "", true},
		{"cycle", 3, map[int64]dingTalkDeptForGrouping{3: {Name: "A", ParentID: 2}, 2: {Name: "B", ParentID: 3}}, "", true},
		{"missing name", 3, map[int64]dingTalkDeptForGrouping{3: {ParentID: 1}, 1: {Name: "Company", ParentID: 0}}, "", true},
		{"invalid parent", 3, map[int64]dingTalkDeptForGrouping{3: {Name: "A", ParentID: -1}}, "", true},
		{"premature zero parent", 3, map[int64]dingTalkDeptForGrouping{3: {Name: "A", ParentID: 0}}, "", true},
		{"invalid root parent", 1, map[int64]dingTalkDeptForGrouping{1: {Name: "Company", ParentID: 99}}, "", true},
		{"invalid start", 0, nil, "", true},
		{"depth limit", 100, nil, "", true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			calls := 0
			groupingTestServer(t, func(w http.ResponseWriter, r *http.Request) {
				calls++
				var payload struct {
					ID int64 `json:"dept_id"`
				}
				if err := json.NewDecoder(r.Body).Decode(&payload); err != nil {
					t.Error(err)
				}
				dept, ok := tc.departments[payload.ID]
				if tc.name == "depth limit" {
					dept, ok = dingTalkDeptForGrouping{Name: "A", ParentID: payload.ID - 1}, true
				}
				if !ok {
					_, _ = w.Write([]byte(`{"errcode":500,"errmsg":"SECRET-UPSTREAM-BODY"}`))
					return
				}
				_ = json.NewEncoder(w).Encode(map[string]any{"errcode": 0, "result": dept})
			})
			ding := &dingTalkGroupingClient{token: "test-token", expiresAt: time.Now().Add(time.Hour)}
			got, err := ding.departmentPath(context.Background(), tc.start)
			if got != tc.want || (err != nil) != tc.wantErr {
				t.Fatalf("path=%q, err=%v; want %q, error=%v", got, err, tc.want, tc.wantErr)
			}
			if tc.name == "root self parent" && calls != 1 {
				t.Fatalf("root fetched %d times", calls)
			}
		})
	}
}

func TestHRPrimaryLookupValidatesValues(t *testing.T) {
	fieldResponse := func(values string) string {
		return `{"result":[{"userId":"bai-hao","fieldDataList":[{"fieldCode":"sys00-mainDeptId","fieldValueList":` + values + `}]}]}`
	}
	cases := []struct {
		name, body string
		want       int64
	}{
		{"duplicate same ID is one unique ID", fieldResponse(`[{"value":"1062981704"},{"value":"1062981704"}]`), 1062981704},
		{"ambiguous members", fieldResponse(`[{"value":"1062981704"},{"value":"573055653"}]`), 0},
		{"ambiguous fields", `{"result":[{"userId":"bai-hao","fieldDataList":[{"fieldCode":"sys00-mainDeptId","fieldValueList":[{"value":"1062981704"}]},{"fieldCode":"sys00-mainDeptId","fieldValueList":[{"value":"573055653"}]}]}]}`, 0},
		{"zero", fieldResponse(`[{"value":"0"}]`), 0},
		{"negative", fieldResponse(`[{"value":"-1062981704"}]`), 0},
		{"plus sign", fieldResponse(`[{"value":"+1062981704"}]`), 0},
		{"whitespace", fieldResponse(`[{"value":" 1062981704"}]`), 0},
		{"decimal", fieldResponse(`[{"value":"1062981704.0"}]`), 0},
		{"overflow", fieldResponse(`[{"value":"9223372036854775808"}]`), 0},
		{"numeric JSON instead of string", fieldResponse(`[{"value":1062981704}]`), 0},
		{"null value", fieldResponse(`[{"value":null}]`), 0},
		{"label only", fieldResponse(`[{"label":"1062981704"}]`), 0},
		{"empty value list", fieldResponse(`[]`), 0},
		{"null value list", fieldResponse(`null`), 0},
		{"other field code", strings.ReplaceAll(hrPrimaryValidResponse, "sys00-mainDeptId", "displayDepartment"), 0},
		{"trailing JSON", hrPrimaryValidResponse + `{}`, 0},
		{"success false", strings.Replace(hrPrimaryValidResponse, `{"result":`, `{"success":false,"result":`, 1), 0},
		{"permission with otherwise valid result", strings.Replace(hrPrimaryValidResponse, `{"result":`, `{"code":"Forbidden","result":`, 1), 0},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("DINGTALK_HR_PRIMARY_ENABLED", "true")
			t.Setenv("DINGTALK_AGENT_ID", "123456")
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { _, _ = w.Write([]byte(tc.body)) }))
			defer server.Close()
			ding := &dingTalkGroupingClient{token: "test-token", expiresAt: time.Now().Add(time.Hour), httpClient: server.Client(), hrEndpoint: server.URL}
			id, err := ding.primaryDepartmentID(context.Background(), "bai-hao", dingTalkUserForGrouping{DeptIDs: []int64{573055653, 1062981704}})
			if id != tc.want || (err != nil) != (tc.want == 0) {
				t.Fatalf("ID=%d, err=%v; want %d", id, err, tc.want)
			}
			if err != nil && err.Error() != "DingTalk HR primary department lookup failed" {
				t.Fatalf("unsafe error %q", err)
			}
		})
	}
}

func TestHRPrimaryLoginUpstreamFailuresAreSafe(t *testing.T) {
	for _, path := range []string{"/api/get-users", "/gettoken", "/topapi/v2/user/get", "/v1.0/hrm/rosters/lists/query", "/topapi/v2/department/get"} {
		t.Run(path, func(t *testing.T) {
			user := groupingTestDB(t)
			beforeUser, beforeDB := *user, groupingSnapshot(t)
			hrCalls := 0
			groupingTestServer(t, groupingLoginHandler(t, hrPrimaryValidResponse, 200, false, &hrCalls))
			underlying := http.DefaultTransport
			http.DefaultTransport = oauthGroupingTransport(func(r *http.Request) (*http.Response, error) {
				if r.URL.Path == path {
					return nil, fmt.Errorf("SECRET-TRANSPORT-ERROR https://upstream.invalid/?access_token=test-token")
				}
				return underlying.RoundTrip(r)
			})
			var logs bytes.Buffer
			common.LogWriterMu.Lock()
			oldWriter := gin.DefaultWriter
			gin.DefaultWriter = &logs
			common.LogWriterMu.Unlock()
			t.Cleanup(func() { common.LogWriterMu.Lock(); gin.DefaultWriter = oldWriter; common.LogWriterMu.Unlock() })
			syncOAuthDingTalkUserGroup(user, "provider-id")
			if !reflect.DeepEqual(beforeUser, *user) || beforeDB != groupingSnapshot(t) {
				t.Fatal("failed upstream request mutated user or tokens")
			}
			if logs.Len() == 0 {
				t.Fatal("expected a safe failure log")
			}
			for _, secret := range []string{"SECRET", "https://", "http://", "test-token", "test-only", "access_token"} {
				if strings.Contains(logs.String(), secret) {
					t.Fatalf("unsafe log includes %q: %s", secret, logs.String())
				}
			}
		})
	}
}

func TestHRPrimaryDoesNotFollowRedirect(t *testing.T) {
	t.Setenv("DINGTALK_HR_PRIMARY_ENABLED", "true")
	t.Setenv("DINGTALK_AGENT_ID", "123456")
	calls := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		if r.URL.Path == "/redirected" {
			t.Error("followed HR redirect with access-token header")
		}
		http.Redirect(w, r, "/redirected", http.StatusTemporaryRedirect)
	}))
	defer server.Close()
	ding := &dingTalkGroupingClient{token: "test-token", expiresAt: time.Now().Add(time.Hour), hrEndpoint: server.URL, httpClient: server.Client()}
	id, err := ding.primaryDepartmentID(context.Background(), "bai-hao", dingTalkUserForGrouping{DeptIDs: []int64{1062981704}})
	if err == nil || id != 0 || calls != 1 {
		t.Fatalf("id=%d, err=%v, calls=%d", id, err, calls)
	}
}
