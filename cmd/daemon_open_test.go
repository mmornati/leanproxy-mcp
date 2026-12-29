package cmd

import (
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"strings"
	"testing"

	"github.com/mmornati/leanproxy-mcp/pkg/dashboard"
)

// `daemon open` hands the browser a one-time sign-in link, never the
// token; the code in it opens a session through the dashboard's exchange
// endpoint. A dashboard without a token opens directly.
func TestDashboardOpenURL(t *testing.T) {
	const token = "a-dashboard-token-0123456789"
	logger := slog.New(slog.DiscardHandler)
	srv, err := dashboard.ListenAndServe(dashboard.Config{Bind: "127.0.0.1:0", Token: token}, logger)
	if err != nil {
		t.Fatal(err)
	}
	defer srv.Close()
	base := "http://" + srv.Addr

	link, err := dashboardOpenURL(base, token)
	if err != nil {
		t.Fatal(err)
	}
	u, err := url.Parse(link)
	if err != nil {
		t.Fatal(err)
	}
	code := u.Query().Get("code")
	if u.Path != "/login" || len(code) < 32 || strings.Contains(link, token) || u.Query().Has("token") {
		t.Fatalf("sign-in link = %q: want /login?code=<one-time code> without the token", link)
	}
	page, err := http.Get(link)
	if err != nil {
		t.Fatal(err)
	}
	page.Body.Close()
	if page.StatusCode != http.StatusOK || len(page.Cookies()) != 0 {
		t.Fatalf("sign-in page = %d, cookies %v", page.StatusCode, page.Cookies())
	}
	resp, err := http.PostForm(base+"/login/session", url.Values{"code": {code}})
	if err != nil {
		t.Fatal(err)
	}
	session, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK || len(session) < 32 {
		t.Fatalf("exchange = %d %q", resp.StatusCode, session)
	}
	req, _ := http.NewRequest(http.MethodGet, base+"/api/dashboard", nil)
	req.Header.Set("Authorization", "Bearer "+string(session))
	data, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	data.Body.Close()
	if data.StatusCode != http.StatusOK {
		t.Fatalf("data request with the session = %d, want 200", data.StatusCode)
	}

	if _, err := dashboardOpenURL(base, "not-the-token-0123456789"); err == nil {
		t.Fatal("a wrong token must not produce a sign-in link")
	}

	open, err := dashboard.ListenAndServe(dashboard.Config{Bind: "127.0.0.1:0"}, logger)
	if err != nil {
		t.Fatal(err)
	}
	defer open.Close()
	link, err = dashboardOpenURL("http://"+open.Addr, token)
	if err != nil || link != "http://"+open.Addr+"/" {
		t.Fatalf("token-less dashboard: link = %q, err = %v; want the dashboard itself", link, err)
	}
}
