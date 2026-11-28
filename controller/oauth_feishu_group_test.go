package controller

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func resetFeishuTokenCacheForTest() {
	feishuTokenCache.Lock()
	feishuTokenCache.token = ""
	feishuTokenCache.appID = ""
	feishuTokenCache.Unlock()
}

func newFakeFeishu(t *testing.T, depts map[string]feishuDeptForGrouping, failDept string) *httptest.Server {
	t.Helper()
	mux := http.NewServeMux()
	mux.HandleFunc("/open-apis/auth/v3/tenant_access_token/internal", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{"code": 0, "msg": "ok", "tenant_access_token": "t-test", "expire": 7200})
	})
	mux.HandleFunc("/open-apis/contact/v3/departments/", func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer t-test" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		id := strings.TrimPrefix(r.URL.Path, "/open-apis/contact/v3/departments/")
		if id == failDept {
			_ = json.NewEncoder(w).Encode(map[string]any{"code": 99991672, "msg": "no permission"})
			return
		}
		d, ok := depts[id]
		if !ok {
			_ = json.NewEncoder(w).Encode(map[string]any{"code": 40004, "msg": "not found"})
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"code": 0, "msg": "ok", "data": map[string]any{"department": d}})
	})
	mux.HandleFunc("/open-apis/contact/v3/users/", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{"code": 0, "msg": "ok", "data": map[string]any{"user": map[string]any{
			"name":           "张三",
			"department_ids": []string{"od_b", "od_c"},
			"orders":         []map[string]any{{"department_id": "od_b", "is_primary_dept": false}, {"department_id": "od_c", "is_primary_dept": true}},
		}}})
	})
	srv := httptest.NewServer(mux)
	old := feishuAPIBase
	feishuAPIBase = srv.URL
	t.Setenv("FEISHU_APP_ID", "cli_test")
	t.Setenv("FEISHU_APP_SECRET", "secret")
	resetFeishuTokenCacheForTest()
	t.Cleanup(func() { srv.Close(); feishuAPIBase = old; resetFeishuTokenCacheForTest() })
	return srv
}

func TestPrimaryDeptForFeishu(t *testing.T) {
	cases := []struct {
		name string
		in   feishuUserForGrouping
		want string
	}{
		{"primary flag wins", feishuUserForGrouping{DepartmentIDs: []string{"a", "b"}, Orders: []struct {
			DepartmentID  string `json:"department_id"`
			IsPrimaryDept bool   `json:"is_primary_dept"`
		}{{"a", false}, {"b", true}}}, "b"},
		{"falls back to first department", feishuUserForGrouping{DepartmentIDs: []string{"x", "y"}}, "x"},
		{"root only means no department", feishuUserForGrouping{DepartmentIDs: []string{"0"}}, ""},
		{"empty", feishuUserForGrouping{}, ""},
		{"skips root in fallback", feishuUserForGrouping{DepartmentIDs: []string{"0", "z"}}, "z"},
	}
	for _, c := range cases {
		if got := primaryDeptForFeishu(c.in); got != c.want {
			t.Errorf("%s: got %q want %q", c.name, got, c.want)
		}
	}
}

func TestFeishuDepartmentPath(t *testing.T) {
	depts := map[string]feishuDeptForGrouping{
		"od_a": {Name: "研发中心", ParentDeptID: "0"},
		"od_b": {Name: "AI应用部", ParentDeptID: "od_a"},
		"od_c": {Name: "算法组", ParentDeptID: "od_b"},
	}
	newFakeFeishu(t, depts, "")
	got, err := feishuDepartmentPath(context.Background(), "od_c")
	if err != nil {
		t.Fatal(err)
	}
	if got != "研发中心-AI应用部-算法组" {
		t.Fatalf("got %q", got)
	}
}

func TestFeishuDepartmentPathStripsCompanyRoot(t *testing.T) {
	depts := map[string]feishuDeptForGrouping{
		"od_root": {Name: "深圳市德兰明海新能源股份有限公司", ParentDeptID: "0"},
		"od_a":    {Name: "研发中心", ParentDeptID: "od_root"},
	}
	newFakeFeishu(t, depts, "")
	got, err := feishuDepartmentPath(context.Background(), "od_a")
	if err != nil || got != "研发中心" {
		t.Fatalf("got %q err %v", got, err)
	}
}

func TestFeishuDepartmentPathAncestorFailureReturnsError(t *testing.T) {
	depts := map[string]feishuDeptForGrouping{
		"od_a": {Name: "研发中心", ParentDeptID: "0"},
		"od_b": {Name: "AI应用部", ParentDeptID: "od_a"},
	}
	newFakeFeishu(t, depts, "od_a") // the top ancestor lookup fails
	got, err := feishuDepartmentPath(context.Background(), "od_b")
	if err == nil || got != "" {
		t.Fatalf("expected error and empty path, got %q err %v", got, err)
	}
}

func TestFeishuDepartmentPathCycleIsBounded(t *testing.T) {
	depts := map[string]feishuDeptForGrouping{
		"od_a": {Name: "A", ParentDeptID: "od_b"},
		"od_b": {Name: "B", ParentDeptID: "od_a"},
	}
	newFakeFeishu(t, depts, "")
	if _, err := feishuDepartmentPath(context.Background(), "od_a"); err == nil {
		t.Fatal("expected error for cyclic department tree")
	}
}

func TestFeishuUserPrimaryDepartment(t *testing.T) {
	newFakeFeishu(t, nil, "")
	u, err := feishuUser(context.Background(), "ou_test")
	if err != nil {
		t.Fatal(err)
	}
	if u.Name != "张三" || primaryDeptForFeishu(u) != "od_c" {
		t.Fatalf("unexpected user %+v primary %q", u, primaryDeptForFeishu(u))
	}
}
