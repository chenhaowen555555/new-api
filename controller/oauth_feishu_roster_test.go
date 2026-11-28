package controller

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"
)

func resetFeishuRosterForTest() {
	feishuRoster.Lock()
	feishuRoster.byMobile = nil
	feishuRoster.builtAt = time.Time{}
	feishuRoster.retryAt = time.Time{}
	feishuRoster.lastErr = nil
	feishuRoster.Unlock()
}

// newRosterFeishu serves a tiny directory:
//
//	root(0):  ou_1 (+86 138 0013 8000)
//	od_a:     ou_1 again (same person, second department), ou_2 (13900139000)
//	od_b:     ou_3 (139-0013-9000, same number as ou_2 -> ambiguous), ou_4 (no mobile)
//
// The department list is served in two pages. failDept makes that department
// return a permission error.
func newRosterFeishu(t *testing.T, failDept string, memberCalls *int32) {
	t.Helper()
	members := map[string][]map[string]any{
		"0":    {{"open_id": "ou_1", "mobile": "+8613800138000"}},
		"od_a": {{"open_id": "ou_1", "mobile": "+8613800138000"}, {"open_id": "ou_2", "mobile": "13900139000"}},
		"od_b": {{"open_id": "ou_3", "mobile": "139-0013-9000"}, {"open_id": "ou_4", "mobile": ""}},
	}
	mux := http.NewServeMux()
	mux.HandleFunc("/open-apis/auth/v3/tenant_access_token/internal", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{"code": 0, "msg": "ok", "tenant_access_token": "t-test", "expire": 7200})
	})
	mux.HandleFunc("/open-apis/contact/v3/departments/0/children", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("page_token") == "" {
			_ = json.NewEncoder(w).Encode(map[string]any{"code": 0, "data": map[string]any{
				"items": []map[string]any{{"open_department_id": "od_a"}}, "has_more": true, "page_token": "p2"}})
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"code": 0, "data": map[string]any{
			"items": []map[string]any{{"open_department_id": "od_b"}}, "has_more": false}})
	})
	mux.HandleFunc("/open-apis/contact/v3/users/find_by_department", func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(memberCalls, 1)
		if r.Header.Get("Authorization") != "Bearer t-test" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		dep := r.URL.Query().Get("department_id")
		if dep == failDept {
			_ = json.NewEncoder(w).Encode(map[string]any{"code": 99991672, "msg": "no permission"})
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"code": 0, "data": map[string]any{"items": members[dep], "has_more": false}})
	})
	srv := httptest.NewServer(mux)
	old := feishuAPIBase
	feishuAPIBase = srv.URL
	t.Setenv("FEISHU_APP_ID", "cli_test")
	t.Setenv("FEISHU_APP_SECRET", "secret")
	resetFeishuTokenCacheForTest()
	resetFeishuRosterForTest()
	t.Cleanup(func() { srv.Close(); feishuAPIBase = old; resetFeishuTokenCacheForTest(); resetFeishuRosterForTest() })
}

func TestNormalizeMobile(t *testing.T) {
	cases := map[string]string{
		"13800138000":       "13800138000",
		"+8613800138000":    "13800138000",
		"+86 138-0013-8000": "13800138000",
		"(86)138 0013 8000": "13800138000",
		"":                  "",
		"12345":             "",
		"abc":               "",
		"0086 13800138000":  "13800138000",
		"+1 (415) 555-0132": "14155550132",
	}
	for in, want := range cases {
		if got := normalizeMobile(in); got != want {
			t.Errorf("normalizeMobile(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestFeishuOpenIDByMobile(t *testing.T) {
	var calls int32
	newRosterFeishu(t, "", &calls)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	cases := []struct {
		name, mobile, want string
	}{
		{"plain number", "13800138000", "ou_1"},
		{"with country code and spaces", "+86 138 0013 8000", "ou_1"},
		{"person listed in two departments", "13800138000", "ou_1"},
		{"number shared by two people is unknown", "13900139000", ""},
		{"number not in feishu", "13700137000", ""},
		{"empty", "", ""},
	}
	for _, c := range cases {
		got, err := feishuOpenIDByMobile(ctx, c.mobile)
		if err != nil {
			t.Fatalf("%s: %v", c.name, err)
		}
		if got != c.want {
			t.Errorf("%s: got %q, want %q", c.name, got, c.want)
		}
	}
	// 3 departments (root + od_a + od_b) read once; later lookups use the cache.
	if n := atomic.LoadInt32(&calls); n != 3 {
		t.Errorf("member requests = %d, want 3 (directory should be read once)", n)
	}
}

func TestFeishuRosterFailureIsNotCachedAndBacksOff(t *testing.T) {
	var calls int32
	newRosterFeishu(t, "od_b", &calls)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	if _, err := feishuOpenIDByMobile(ctx, "13800138000"); err == nil {
		t.Fatal("expected an error when one department cannot be read")
	}
	feishuRoster.Lock()
	cached := feishuRoster.byMobile != nil
	feishuRoster.Unlock()
	if cached {
		t.Fatal("a half-read directory must not be cached")
	}
	before := atomic.LoadInt32(&calls)
	if _, err := feishuOpenIDByMobile(ctx, "13800138000"); err == nil {
		t.Fatal("expected an error while backing off")
	}
	if after := atomic.LoadInt32(&calls); after != before {
		t.Errorf("made %d new requests during back-off, want 0", after-before)
	}
}

func TestFeishuRosterServesStaleWhileRefreshing(t *testing.T) {
	var calls int32
	newRosterFeishu(t, "", &calls)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if id, err := feishuOpenIDByMobile(ctx, "13800138000"); err != nil || id != "ou_1" {
		t.Fatalf("first lookup: id=%q err=%v", id, err)
	}
	// Make the cache stale; the next lookup must still answer from it.
	feishuRoster.Lock()
	feishuRoster.builtAt = time.Now().Add(-2 * feishuRosterTTL)
	feishuRoster.Unlock()
	if id, err := feishuOpenIDByMobile(ctx, "13800138000"); err != nil || id != "ou_1" {
		t.Fatalf("stale lookup: id=%q err=%v", id, err)
	}
	// Let the background refresh finish so cleanup does not race with it.
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		feishuRoster.Lock()
		busy := feishuRoster.building != nil
		feishuRoster.Unlock()
		if !busy {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("background refresh did not finish")
}
