package controller

import (
	"context"
	"fmt"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/QuantumNous/new-api/common"
)

// Mobile-number fallback for Feishu department grouping.
//
// A Casdoor user that was created through another provider (for example
// DingTalk) has no Feishu binding, so the open_id cannot be read from Casdoor.
// Feishu does not let this app look a person up by mobile (that needs the extra
// scope contact:user.id:readonly), but the directory scopes we already have can
// list every department and its members together with their mobile number. We
// keep an in-memory map "normalized mobile -> open_id" for an hour and use it
// only when the Casdoor user has no Feishu binding.
//
// Nothing but the mobile -> open_id map is kept, and mobiles are never logged.
// A mobile shared by two different Feishu people is treated as unknown.

const (
	feishuRosterTTL          = time.Hour
	feishuRosterRetryBackoff = time.Minute
	feishuRosterWorkers      = 8
	feishuRosterBuildTimeout = 2 * time.Minute
)

var feishuRoster struct {
	sync.Mutex
	byMobile map[string]string // normalized mobile -> open_id ("" = ambiguous)
	builtAt  time.Time
	retryAt  time.Time
	building chan struct{} // non-nil while a build runs; closed when it ends
	lastErr  error
}

// normalizeMobile keeps the digits and, for numbers with a country code, the
// last 11 digits ("+86 138-0013-8000" and "13800138000" are the same person).
// Anything shorter than 7 digits is not a usable mobile.
func normalizeMobile(s string) string {
	var b strings.Builder
	for _, r := range s {
		if r >= '0' && r <= '9' {
			b.WriteRune(r)
		}
	}
	d := b.String()
	if len(d) > 11 {
		d = d[len(d)-11:]
	}
	if len(d) < 7 {
		return ""
	}
	return d
}

type feishuRosterUser struct {
	OpenID string `json:"open_id"`
	Mobile string `json:"mobile"`
}

func feishuAllDepartmentIDs(ctx context.Context) ([]string, error) {
	ids := []string{feishuRootDepartmentID}
	pageToken := ""
	for {
		var out struct {
			Items []struct {
				OpenDepartmentID string `json:"open_department_id"`
			} `json:"items"`
			HasMore   bool   `json:"has_more"`
			PageToken string `json:"page_token"`
		}
		path := "/open-apis/contact/v3/departments/" + feishuRootDepartmentID +
			"/children?fetch_child=true&page_size=50&department_id_type=open_department_id"
		if pageToken != "" {
			path += "&page_token=" + url.QueryEscape(pageToken)
		}
		if err := feishuGet(ctx, path, &out); err != nil {
			return nil, err
		}
		for _, it := range out.Items {
			if it.OpenDepartmentID != "" {
				ids = append(ids, it.OpenDepartmentID)
			}
		}
		if !out.HasMore || out.PageToken == "" {
			return ids, nil
		}
		pageToken = out.PageToken
	}
}

func feishuDepartmentMembers(ctx context.Context, deptID string) ([]feishuRosterUser, error) {
	var all []feishuRosterUser
	pageToken := ""
	for {
		var out struct {
			Items     []feishuRosterUser `json:"items"`
			HasMore   bool               `json:"has_more"`
			PageToken string             `json:"page_token"`
		}
		path := "/open-apis/contact/v3/users/find_by_department?department_id=" + url.QueryEscape(deptID) +
			"&department_id_type=open_department_id&user_id_type=open_id&page_size=50"
		if pageToken != "" {
			path += "&page_token=" + url.QueryEscape(pageToken)
		}
		if err := feishuGet(ctx, path, &out); err != nil {
			return nil, err
		}
		all = append(all, out.Items...)
		if !out.HasMore || out.PageToken == "" {
			return all, nil
		}
		pageToken = out.PageToken
	}
}

// buildFeishuRoster reads the whole directory. It fails as a whole if any
// department cannot be read, so a half-read directory is never cached.
func buildFeishuRoster(ctx context.Context) (map[string]string, error) {
	ids, err := feishuAllDepartmentIDs(ctx)
	if err != nil {
		return nil, err
	}
	var (
		mu       sync.Mutex
		wg       sync.WaitGroup
		firstErr error
		byMobile = map[string]string{}
		jobs     = make(chan string)
	)
	for i := 0; i < feishuRosterWorkers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for id := range jobs {
				members, err := feishuDepartmentMembers(ctx, id)
				mu.Lock()
				if err != nil {
					if firstErr == nil {
						firstErr = err
					}
					mu.Unlock()
					continue
				}
				for _, m := range members {
					key := normalizeMobile(m.Mobile)
					if key == "" || m.OpenID == "" {
						continue
					}
					if prev, ok := byMobile[key]; ok && prev != m.OpenID {
						byMobile[key] = "" // two different people share it
					} else {
						byMobile[key] = m.OpenID
					}
				}
				mu.Unlock()
			}
		}()
	}
	for _, id := range ids {
		jobs <- id
	}
	close(jobs)
	wg.Wait()
	if firstErr != nil {
		return nil, firstErr
	}
	return byMobile, nil
}

// startFeishuRosterBuildLocked starts a background build unless one is running
// or a recent failure asks us to back off. The caller holds feishuRoster's lock.
func startFeishuRosterBuildLocked() chan struct{} {
	if feishuRoster.building != nil {
		return feishuRoster.building
	}
	if time.Now().Before(feishuRoster.retryAt) {
		return nil
	}
	done := make(chan struct{})
	feishuRoster.building = done
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), feishuRosterBuildTimeout)
		defer cancel()
		m, err := buildFeishuRoster(ctx)
		feishuRoster.Lock()
		if err != nil {
			feishuRoster.lastErr = err
			feishuRoster.retryAt = time.Now().Add(feishuRosterRetryBackoff)
			common.SysLog("[OAuth-Feishu-Group] roster build failed: " + err.Error())
		} else {
			feishuRoster.byMobile = m
			feishuRoster.builtAt = time.Now()
			feishuRoster.lastErr = nil
			common.SysLog(fmt.Sprintf("[OAuth-Feishu-Group] roster loaded: %d mobile numbers", len(m)))
		}
		feishuRoster.building = nil
		feishuRoster.Unlock()
		close(done)
	}()
	return done
}

// warmFeishuRoster starts loading the directory in the background if it is
// missing or stale, so the first mobile lookup does not have to wait for it.
func warmFeishuRoster() {
	feishuRoster.Lock()
	defer feishuRoster.Unlock()
	if feishuRoster.byMobile == nil || time.Since(feishuRoster.builtAt) >= feishuRosterTTL {
		startFeishuRosterBuildLocked()
	}
}

func currentFeishuRoster(ctx context.Context) (map[string]string, error) {
	feishuRoster.Lock()
	if feishuRoster.byMobile != nil && time.Since(feishuRoster.builtAt) < feishuRosterTTL {
		m := feishuRoster.byMobile
		feishuRoster.Unlock()
		return m, nil
	}
	done := startFeishuRosterBuildLocked()
	stale := feishuRoster.byMobile
	lastErr := feishuRoster.lastErr
	feishuRoster.Unlock()
	if stale != nil { // serve the old directory while the refresh runs
		return stale, nil
	}
	if done == nil {
		return nil, fmt.Errorf("feishu roster unavailable (backing off after: %v)", lastErr)
	}
	select {
	case <-done:
	case <-ctx.Done():
		return nil, fmt.Errorf("feishu roster not ready yet: %w", ctx.Err())
	}
	feishuRoster.Lock()
	defer feishuRoster.Unlock()
	if feishuRoster.byMobile == nil {
		return nil, fmt.Errorf("feishu roster build failed: %v", feishuRoster.lastErr)
	}
	return feishuRoster.byMobile, nil
}

// feishuOpenIDByMobile returns the open_id of the Feishu person with this
// mobile, or "" when there is none or the mobile is ambiguous.
func feishuOpenIDByMobile(ctx context.Context, mobile string) (string, error) {
	key := normalizeMobile(mobile)
	if key == "" {
		return "", nil
	}
	m, err := currentFeishuRoster(ctx)
	if err != nil {
		return "", err
	}
	return m[key], nil
}
