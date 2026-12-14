package web

import (
	"fmt"
	"github.com/cca2878/crawlbox/internal/model"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/cca2878/crawlbox/internal/app"
	"github.com/cca2878/crawlbox/internal/catalog"
	"golang.org/x/crypto/bcrypt"
)

func TestUIPagesAndTokenFlow(t *testing.T) {
	store, err := catalog.Open(filepath.Join(t.TempDir(), "catalog.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	if err := store.Register(t.Context(), map[string]string{"alpha": "fixture"}); err != nil {
		t.Fatal(err)
	}
	hash, err := bcrypt.GenerateFromPassword([]byte("password"), bcrypt.MinCost)
	if err != nil {
		t.Fatal(err)
	}
	server := &Server{App: &app.App{Store: store}, Credentials: Credentials{Username: "admin", PasswordHash: string(hash)}}
	handler := server.Handler()
	request := func(method, path, body string) *httptest.ResponseRecorder {
		t.Helper()
		r := httptest.NewRequest(method, path, strings.NewReader(body))
		r.SetBasicAuth("admin", "password")
		r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, r)
		return w
	}
	for page, heading := range map[string]string{"sources": "数据源", "runs": "运行记录", "revisions": "版本历史", "tokens": "API Token", "settings": "服务设置", "unknown": "数据源"} {
		w := request("GET", "/ui/?page="+page, "")
		if w.Code != 200 || !strings.Contains(w.Body.String(), "<h2>"+heading+"</h2>") || strings.Count(w.Body.String(), "<h2>") != 1 {
			t.Fatalf("page %s: %d %s", page, w.Code, w.Body.String())
		}
	}
	w := request("POST", "/ui/tokens", url.Values{"name": {"<script>test</script>"}, "sources": {"alpha"}}.Encode())
	if w.Code != 200 || w.Header().Get("Cache-Control") != "no-store" || !strings.Contains(w.Body.String(), "请保存 Token") || strings.Contains(w.Body.String(), "<script>test</script>") || !strings.HasSuffix(strings.TrimSpace(w.Body.String()), "</html>") {
		t.Fatalf("token response: %d %s", w.Code, w.Body.String())
	}
	if strings.Contains(request("GET", "/ui/?page=tokens", "").Body.String(), "请保存 Token") {
		t.Fatal("secret reappeared on GET")
	}
	tokens, err := store.Tokens(t.Context())
	if err != nil || len(tokens) != 1 {
		t.Fatalf("tokens: %v %v", tokens, err)
	}
	listing := request("GET", "/ui/?page=tokens", "").Body.String()
	id := tokens[0].ID
	if !strings.Contains(listing, "<code>"+id[:3]+"***"+id[len(id)-3:]+".***</code>") || strings.Contains(listing, "<code>"+id+"</code>") {
		t.Fatal("token identifier is not visibly distinguished from a usable token")
	}
	w = request("POST", "/ui/tokens/"+tokens[0].ID+"/revoke", "")
	if w.Code != 303 || w.Header().Get("Location") != "/ui/?page=tokens" {
		t.Fatalf("revoke: %d %s", w.Code, w.Header().Get("Location"))
	}
}

func TestTokenScopeEditAndStylesheet(t *testing.T) {
	store, err := catalog.Open(filepath.Join(t.TempDir(), "catalog.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	if err := store.Register(t.Context(), map[string]string{"alpha": "fixture", "beta": "fixture"}); err != nil {
		t.Fatal(err)
	}
	hash, err := bcrypt.GenerateFromPassword([]byte("password"), bcrypt.MinCost)
	if err != nil {
		t.Fatal(err)
	}
	server := &Server{
		App: &app.App{
			Store: store,
			Sources: map[string]app.Loaded{
				"alpha": {},
				"beta":  {},
			},
		},
		Credentials: Credentials{Username: "admin", PasswordHash: string(hash)},
	}
	handler := server.Handler()
	req := func(method, path, body string, auth bool) *httptest.ResponseRecorder {
		t.Helper()
		r := httptest.NewRequest(method, path, strings.NewReader(body))
		if auth {
			r.SetBasicAuth("admin", "password")
		}
		if body != "" {
			r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		}
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, r)
		return w
	}

	// Stylesheet is protected and served under /ui/ui.css; HTML uses style-src 'self'.
	if w := req("GET", "/ui/ui.css", "", false); w.Code != 401 {
		t.Fatalf("unauthenticated css %d", w.Code)
	}
	if w := req("GET", "/ui/ui.css", "", true); w.Code != 200 || !strings.HasPrefix(w.Header().Get("Content-Type"), "text/css") || !strings.Contains(w.Body.String(), ".badge") {
		t.Fatalf("css %d %q", w.Code, w.Header().Get("Content-Type"))
	}
	tok, secret, err := store.CreateToken(t.Context(), "client", []string{"alpha"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	page := req("GET", "/ui/?page=tokens", "", true)
	if !strings.Contains(page.Header().Get("Content-Security-Policy"), "style-src 'self'") {
		t.Fatalf("csp %q", page.Header().Get("Content-Security-Policy"))
	}
	if !strings.Contains(page.Body.String(), "/ui/tokens/"+tok.ID+"/sources") {
		t.Fatal("missing scope edit form")
	}

	// Edit authorized sources to beta only and verify immediate effect on the same secret.
	w := req("POST", "/ui/tokens/"+tok.ID+"/sources", url.Values{"sources": {"beta"}}.Encode(), true)
	if w.Code != 303 || w.Header().Get("Location") != "/ui/?page=tokens" {
		t.Fatalf("update sources %d %s", w.Code, w.Body.String())
	}
	got, err := store.Authenticate(t.Context(), secret)
	if err != nil || len(got.Sources) != 1 || got.Sources[0] != "beta" {
		t.Fatalf("authenticated scope %+v %v", got, err)
	}
	if w := req("POST", "/ui/tokens/"+tok.ID+"/sources", "", true); w.Code != 400 {
		t.Fatalf("empty sources %d", w.Code)
	}
	if w := req("POST", "/ui/tokens/nonexistent/sources", url.Values{"sources": {"alpha"}}.Encode(), true); w.Code != 404 {
		t.Fatalf("missing token %d", w.Code)
	}
	// Pause and re-enable via /ui/tokens/{id}/state.
	if w := req("POST", "/ui/tokens/"+tok.ID+"/state", url.Values{"disabled": {"true"}}.Encode(), true); w.Code != 303 || w.Header().Get("Location") != "/ui/?page=tokens" {
		t.Fatalf("disable token %d %s", w.Code, w.Body.String())
	}
	if _, err := store.Authenticate(t.Context(), secret); err == nil {
		t.Fatal("disabled token authenticated")
	}
	if body := req("GET", "/ui/?page=tokens", "", true).Body.String(); !strings.Contains(body, `badge-warn">disabled</span>`) || !strings.Contains(body, `value="false"`) {
		t.Fatalf("disabled token UI %s", body)
	}
	if w := req("POST", "/ui/tokens/"+tok.ID+"/state", url.Values{"disabled": {"false"}}.Encode(), true); w.Code != 303 {
		t.Fatalf("enable token %d", w.Code)
	}
	if _, err := store.Authenticate(t.Context(), secret); err != nil {
		t.Fatalf("re-enabled auth %v", err)
	}
	if w := req("POST", "/ui/tokens/"+tok.ID+"/state", url.Values{"disabled": {"invalid"}}.Encode(), true); w.Code != 400 {
		t.Fatalf("invalid disabled %d", w.Code)
	}
	if w := req("POST", "/ui/tokens/nonexistent/state", url.Values{"disabled": {"true"}}.Encode(), true); w.Code != 404 {
		t.Fatalf("missing token state %d", w.Code)
	}
	if err := store.Revoke(t.Context(), tok.ID); err != nil {
		t.Fatal(err)
	}
	if w := req("POST", "/ui/tokens/"+tok.ID+"/sources", url.Values{"sources": {"alpha"}}.Encode(), true); w.Code != 409 {
		t.Fatalf("revoked token %d", w.Code)
	}
	if w := req("POST", "/ui/tokens/"+tok.ID+"/state", url.Values{"disabled": {"false"}}.Encode(), true); w.Code != 409 {
		t.Fatalf("revoked token state %d", w.Code)
	}
}

func TestRunResultReplacesStaleProgress(t *testing.T) {
	store, err := catalog.Open(filepath.Join(t.TempDir(), "catalog.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	server := &Server{App: &app.App{Store: store}}
	for status, want := range map[string]string{
		"running":     "正在下载测试文件",
		"succeeded":   "采集成功，已发布新版本。",
		"no_change":   "检查完成，无变化。",
		"failed":      "任务失败，请查看错误详情。",
		"interrupted": "任务已中断。",
	} {
		t.Run(status, func(t *testing.T) {
			run := model.Run{ID: "test-run", Source: "alpha", Status: status, Started: time.Now(), Progress: "正在下载测试文件"}
			if status != "running" {
				finished := time.Now()
				run.Finished = &finished
			}
			if status == "failed" {
				run.Error = "upstream unavailable"
			}
			if err := store.SaveRun(t.Context(), run); err != nil {
				t.Fatal(err)
			}
			w := httptest.NewRecorder()
			server.render(w, httptest.NewRequest("GET", "/ui/?page=runs", nil), "")
			body := w.Body.String()
			if !strings.Contains(body, want) {
				t.Fatalf("missing result %q", want)
			}
			if status != "running" && strings.Contains(body, run.Progress) {
				t.Fatal("stale progress shown as result")
			}
			if run.Error != "" && !strings.Contains(body, run.Error) {
				t.Fatal("error details missing")
			}
		})
	}
}

func TestRunMessageEscapingAndOutcomeBoundary(t *testing.T) {
	store, err := catalog.Open(filepath.Join(t.TempDir(), "catalog.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	server := &Server{App: &app.App{Store: store}}
	for _, status := range []string{"succeeded", "no_change", "running", "failed", "interrupted"} {
		run := model.Run{ID: "message", Source: "alpha", Status: status, Started: time.Now(), Message: "<script>custom-result</script>"}
		if err := store.SaveRun(t.Context(), run); err != nil {
			t.Fatal(err)
		}
		w := httptest.NewRecorder()
		server.render(w, httptest.NewRequest("GET", "/ui/?page=runs", nil), "")
		body := w.Body.String()
		if strings.Contains(body, "<script>") {
			t.Fatal("result interpreted as HTML")
		}
		if strings.Contains(runMessage(run), "custom-result") {
			t.Fatal("plugin message leaked into summary column")
		}
		want := status == "succeeded" || status == "no_change"
		if strings.Contains(body, "&lt;script&gt;custom-result&lt;/script&gt;") != want {
			t.Fatalf("message exposure for %s", status)
		}
		if want {
			start := strings.Index(body, "<details>")
			end := strings.Index(body, "</details>")
			if start < 0 || end < start || !strings.Contains(body[start:end], "插件结果：&lt;script&gt;custom-result&lt;/script&gt;") {
				t.Fatal("plugin result is not inside run details")
			}
		}
	}
}

func TestRunHistoryPagination(t *testing.T) {
	store, err := catalog.Open(filepath.Join(t.TempDir(), "catalog.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	server := &Server{App: &app.App{Store: store}}
	render := func(query string) string {
		t.Helper()
		w := httptest.NewRecorder()
		server.render(w, httptest.NewRequest("GET", "/ui/?page=runs&runs_page="+query, nil), "")
		if w.Code != 200 {
			t.Fatalf("status %d", w.Code)
		}
		return w.Body.String()
	}
	empty := render("1")
	if !strings.Contains(empty, "暂无运行记录") || !strings.Contains(empty, "第 1 / 1 页，共 0 条") || strings.Contains(empty, ">下一页</a>") {
		t.Fatal("incorrect empty pagination")
	}
	// Exceed the former 100-record cutoff. Equal timestamps also exercise stable
	// ordering when an old run receives a status/progress update.
	started := time.Now()
	for i := range 105 {
		run := model.Run{ID: fmt.Sprintf("run-%03d", i), Source: "alpha", Started: started, Status: "succeeded"}
		if err := store.SaveRun(t.Context(), run); err != nil {
			t.Fatal(err)
		}
	}
	if err := store.SaveRun(t.Context(), model.Run{ID: "run-000", Source: "alpha", Started: started, Status: "interrupted"}); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		query string
		page  int
	}{{"", 1}, {"1", 1}, {"2", 2}, {"6", 6}, {"999", 6}, {"-2", 1}, {"invalid", 1}, {"9999999999999999999999999", 1}} {
		t.Run(tc.query, func(t *testing.T) {
			body := render(tc.query)
			if !strings.Contains(body, fmt.Sprintf("第 %d / 6 页，共 105 条", tc.page)) {
				t.Fatal("incorrect page count")
			}
			if strings.Contains(body, ">上一页</a>") != (tc.page > 1) || strings.Contains(body, ">下一页</a>") != (tc.page < 6) {
				t.Fatal("incorrect navigation")
			}
			if tc.page < 6 && !strings.Contains(body, fmt.Sprintf("page=runs&amp;runs_page=%d", tc.page+1)) {
				t.Fatal("incorrect next page URL")
			}
			start, end := (tc.page-1)*20, min(tc.page*20, 105)
			for i := range 105 {
				want := 104-i >= start && 104-i < end
				if strings.Contains(body, fmt.Sprintf("<code>run-%03d</code>", i)) != want {
					t.Fatalf("wrong page for record %d", i)
				}
			}
		})
	}
}
