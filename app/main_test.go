package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func setupTest(t *testing.T) http.Handler {
	t.Helper()
	dir := t.TempDir()
	dataDir = dir
	worldsFile = filepath.Join(dir, "worlds.json")
	composeFile = filepath.Join(dir, "docker-compose.yml")
	tsStateRoot = filepath.Join(dir, "_tailscale")
	os.MkdirAll(tsStateRoot, 0o755)
	orig := requester
	t.Cleanup(func() { requester = orig })
	return routes()
}

func mustLoad(t *testing.T) []world {
	t.Helper()
	ws, err := load()
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	return ws
}

func as(login string, rl role) {
	requester = func(*http.Request) (string, role) { return login, rl }
}

func post(mux http.Handler, path string, form url.Values) int {
	req := httptest.NewRequest("POST", path, strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	return rec.Code
}

func get(mux http.Handler, path string) int {
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest("GET", path, nil))
	return rec.Code
}

func TestRoleEnforcement(t *testing.T) {
	mux := setupTest(t)

	// Readers can look but not touch.
	as("", roleReader)
	if c := get(mux, "/"); c != 200 {
		t.Fatalf("reader GET / = %d, want 200", c)
	}
	if c := get(mux, "/api/worlds"); c != 200 {
		t.Fatalf("reader GET /api/worlds = %d, want 200", c)
	}
	if c := post(mux, "/new", url.Values{"name": {"nope"}}); c != 403 {
		t.Fatalf("reader POST /new = %d, want 403", c)
	}

	// A tailnet user creates a world and owns it.
	as("kid@example.com", roleUser)
	if c := post(mux, "/new", url.Values{"name": {"kidworld"}}); c != 302 {
		t.Fatalf("user POST /new = %d, want 302", c)
	}
	ws := mustLoad(t)
	if len(ws) != 1 || ws[0].Owner != "kid@example.com" {
		t.Fatalf("owner not recorded: %+v", ws)
	}

	// Another user can read it but not manage it.
	as("cousin@example.com", roleUser)
	for _, p := range []string{"/settings/kidworld", "/stop/kidworld",
		"/start/kidworld", "/restart/kidworld", "/delete/kidworld",
		"/backup/kidworld", "/command/kidworld"} {
		if c := post(mux, p, nil); c != 403 {
			t.Fatalf("other user POST %s = %d, want 403", p, c)
		}
	}
	if c := get(mux, "/console/kidworld"); c != 403 {
		t.Fatalf("other user GET /console = %d, want 403", c)
	}
	if c := post(mux, "/clone/kidworld", url.Values{"newname": {"steal"}}); c != 403 {
		t.Fatalf("other user POST /clone = %d, want 403", c)
	}
	if c := post(mux, "/permission/kidworld",
		url.Values{"xuid": {"123456789"}, "level": {"operator"}}); c != 403 {
		t.Fatalf("other user POST /permission = %d, want 403", c)
	}

	// The owner manages their own world.
	as("kid@example.com", roleUser)
	if c := post(mux, "/stop/kidworld", nil); c != 302 {
		t.Fatalf("owner POST /stop = %d, want 302", c)
	}
	if c := post(mux, "/settings/kidworld", url.Values{"mode": {"creative"},
		"difficulty": {"peaceful"}, "default_permission": {"member"}}); c != 302 {
		t.Fatalf("owner POST /settings = %d, want 302", c)
	}

	// Admins manage anything, and their clones become theirs.
	as("ross@example.com", roleAdmin)
	if c := post(mux, "/clone/kidworld", url.Values{"newname": {"kidworld-2"}}); c != 302 {
		t.Fatalf("admin POST /clone = %d, want 302", c)
	}
	if wd := findWorld(mustLoad(t), "kidworld-2"); wd == nil || wd.Owner != "ross@example.com" {
		t.Fatalf("clone owner wrong: %+v", wd)
	}
	if c := post(mux, "/delete/kidworld", nil); c != 302 {
		t.Fatalf("admin POST /delete = %d, want 302", c)
	}
	if findWorld(mustLoad(t), "kidworld") != nil {
		t.Fatal("world not deleted")
	}
}

func TestOwnerlessWorldsAreAdminOnly(t *testing.T) {
	setupTest(t)
	w := world{Name: "legacy"} // e.g. created before ownership existed
	if canManage("kid@example.com", roleUser, &w) {
		t.Fatal("user may not manage an ownerless world")
	}
	if !canManage("anyone@example.com", roleAdmin, &w) {
		t.Fatal("admin must manage an ownerless world")
	}
	owned := world{Name: "w", Owner: "Kid@Example.com"}
	if !canManage("kid@example.com", roleUser, &owned) {
		t.Fatal("owner match must be case-insensitive")
	}
	if canManage("kid@example.com", roleReader, &owned) {
		t.Fatal("reader may not manage even their own world")
	}
}

func TestParseAdmins(t *testing.T) {
	got := parseAdmins(" Ross@github, ,mom@example.com ")
	if len(got) != 2 || got[0] != "ross@github" || got[1] != "mom@example.com" {
		t.Fatalf("parseAdmins = %v", got)
	}
	if len(parseAdmins("")) != 0 {
		t.Fatal("empty PANEL_ADMINS must parse to no admins")
	}
}

func TestListPageNewWorldDialog(t *testing.T) {
	mux := setupTest(t)
	as("kid@example.com", roleUser)
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest("GET", "/", nil))
	body := rec.Body.String()
	for _, want := range []string{`id="newbtn"`, `id="newdlg"`, `id="newcancel"`} {
		if !strings.Contains(body, want) {
			t.Fatalf("user list page missing %q", want)
		}
	}

	as("", roleReader)
	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest("GET", "/", nil))
	if strings.Contains(rec.Body.String(), `id="newbtn"`) {
		t.Fatal("reader must not see the new-world button")
	}
}

func TestListPageFilterThreshold(t *testing.T) {
	mux := setupTest(t)
	as("kid@example.com", roleUser)
	for i := 0; i < 6; i++ {
		post(mux, "/new", url.Values{"name": {fmt.Sprintf("w%d", i)}})
	}
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest("GET", "/", nil))
	if strings.Contains(rec.Body.String(), `id="worldfilter"`) {
		t.Fatal("filter should not appear with only 6 worlds")
	}
	post(mux, "/new", url.Values{"name": {"w6"}})
	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest("GET", "/", nil))
	if !strings.Contains(rec.Body.String(), `id="worldfilter"`) {
		t.Fatal("filter should appear at 7 worlds")
	}
}

func TestGamerulesMapping(t *testing.T) {
	// All off = the explicit vanilla values, so unchecking a box reverts.
	got := gamerules(world{})
	want := [][2]string{
		{"playersleepingpercentage", "100"},
		{"keepinventory", "false"},
		{"mobgriefing", "true"},
		{"showcoordinates", "false"},
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("vanilla gamerules[%d] = %v, want %v", i, got[i], want[i])
		}
	}
	got = gamerules(world{OneSleep: true, KeepInv: true, NoMobGrief: true, ShowCoords: true})
	want = [][2]string{
		{"playersleepingpercentage", "1"},
		{"keepinventory", "true"},
		{"mobgriefing", "false"},
		{"showcoordinates", "true"},
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("all-on gamerules[%d] = %v, want %v", i, got[i], want[i])
		}
	}
}

func TestTogglesPersist(t *testing.T) {
	mux := setupTest(t)
	as("kid@example.com", roleUser)
	if c := post(mux, "/new", url.Values{"name": {"famworld"},
		"one_sleep": {"on"}, "no_mob_grief": {"on"}}); c != 302 {
		t.Fatalf("create = %d", c)
	}
	wd := findWorld(mustLoad(t), "famworld")
	if wd == nil || !wd.OneSleep || wd.KeepInv || !wd.NoMobGrief || wd.ShowCoords {
		t.Fatalf("toggles after create: %+v", wd)
	}

	// Settings without the boxes checked reverts them all to vanilla.
	if c := post(mux, "/settings/famworld", url.Values{"mode": {"survival"},
		"difficulty": {"easy"}, "default_permission": {"member"},
		"keep_inventory": {"on"}}); c != 302 {
		t.Fatalf("settings = %d", c)
	}
	wd = findWorld(mustLoad(t), "famworld")
	if wd == nil || wd.OneSleep || !wd.KeepInv || wd.NoMobGrief || wd.ShowCoords {
		t.Fatalf("toggles after settings: %+v", wd)
	}
}

func TestSortWorlds(t *testing.T) {
	ws := []worldView{
		{world: world{Name: "zeta"}, Status: "stopped"},
		{world: world{Name: "mid"}, Status: "running"},
		{world: world{Name: "alpha"}, Status: "exited"},
		{world: world{Name: "boot"}, Status: "starting"},
	}
	sortWorlds(ws)
	got := []string{ws[0].Name, ws[1].Name, ws[2].Name, ws[3].Name}
	want := []string{"boot", "mid", "alpha", "zeta"}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("sort order = %v, want %v", got, want)
		}
	}
}

func TestWorldDetailPage(t *testing.T) {
	mux := setupTest(t)
	as("kid@example.com", roleUser)
	if c := post(mux, "/new", url.Values{"name": {"pageworld"}}); c != 302 {
		t.Fatalf("create = %d", c)
	}
	as("", roleReader)
	if c := get(mux, "/world/pageworld"); c != 200 {
		t.Fatalf("reader GET /world/pageworld = %d, want 200", c)
	}
	if c := get(mux, "/world/nope"); c != 404 {
		t.Fatalf("GET /world/nope = %d, want 404", c)
	}
}

func TestBackup(t *testing.T) {
	mux := setupTest(t)
	as("kid@example.com", roleUser)
	if c := post(mux, "/new", url.Values{"name": {"bkworld"}}); c != 302 {
		t.Fatalf("create = %d", c)
	}
	if err := os.WriteFile(filepath.Join(dataDir, "bkworld", "marker.txt"), []byte("hi"), 0o644); err != nil {
		t.Fatal(err)
	}

	if c := post(mux, "/backup/bkworld", nil); c != 302 {
		t.Fatalf("backup POST = %d, want 302", c)
	}
	entries, err := os.ReadDir(filepath.Join(dataDir, "_backups", "bkworld"))
	if err != nil || len(entries) != 1 {
		t.Fatalf("expected 1 backup file, got %v (err=%v)", entries, err)
	}
	file := entries[0].Name()
	if !backupFileRe.MatchString(file) {
		t.Fatalf("backup file name = %q", file)
	}

	// Owner can download and delete; a non-owner can't reach either.
	if c := get(mux, "/backup/bkworld/"+file); c != 200 {
		t.Fatalf("download = %d, want 200", c)
	}
	as("cousin@example.com", roleUser)
	if c := get(mux, "/backup/bkworld/"+file); c != 403 {
		t.Fatalf("other user download = %d, want 403", c)
	}
	as("kid@example.com", roleUser)
	if c := post(mux, "/backup/bkworld/"+file+"/delete", nil); c != 302 {
		t.Fatalf("delete = %d, want 302", c)
	}
	if entries, _ := os.ReadDir(filepath.Join(dataDir, "_backups", "bkworld")); len(entries) != 0 {
		t.Fatalf("backup file not deleted: %v", entries)
	}
}

func TestPruneBackups(t *testing.T) {
	dir := t.TempDir()
	for _, n := range []string{"20260101-000000.tar.gz", "20260102-000000.tar.gz", "20260103-000000.tar.gz"} {
		if err := os.WriteFile(filepath.Join(dir, n), []byte("x"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	pruneBackups(dir, 2)
	entries, err := os.ReadDir(dir)
	if err != nil || len(entries) != 2 {
		t.Fatalf("want 2 files after prune, got %v (err=%v)", entries, err)
	}
	if _, err := os.Stat(filepath.Join(dir, "20260101-000000.tar.gz")); !os.IsNotExist(err) {
		t.Fatal("oldest backup should have been pruned")
	}
}

func TestCommand(t *testing.T) {
	mux := setupTest(t)
	origSend := sendCommand
	t.Cleanup(func() { sendCommand = origSend })
	var gotName string
	var gotArgs []string
	sendCommand = func(name string, args []string) error {
		gotName, gotArgs = name, args
		return nil
	}

	as("kid@example.com", roleUser)
	post(mux, "/new", url.Values{"name": {"cmdworld"}})

	if c := post(mux, "/command/cmdworld", url.Values{"cmd": {""}}); c != 400 {
		t.Fatalf("empty command = %d, want 400", c)
	}
	if c := post(mux, "/command/cmdworld", url.Values{"cmd": {"say hello world"}}); c != 204 {
		t.Fatalf("owner command = %d, want 204", c)
	}
	if gotName != "cmdworld" || len(gotArgs) != 3 || gotArgs[0] != "say" {
		t.Fatalf("sendCommand called with (%q, %v)", gotName, gotArgs)
	}

	sendCommand = func(string, []string) error { return errors.New("no such container") }
	if c := post(mux, "/command/cmdworld", url.Values{"cmd": {"say hi"}}); c != 502 {
		t.Fatalf("failed send = %d, want 502", c)
	}
}

func TestWorldDetailOwnerView(t *testing.T) {
	mux := setupTest(t)
	as("kid@example.com", roleUser)
	post(mux, "/new", url.Values{"name": {"detailworld"}})

	req := httptest.NewRequest("GET", "/world/detailworld", nil)
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	if rec.Code != 200 {
		t.Fatalf("owner GET /world/detailworld = %d, want 200", rec.Code)
	}
	body := rec.Body.String()
	// Freshly created worlds are stopped in this docker-less test env, so
	// the live console box is hidden in favor of its placeholder message —
	// but the script block (which no-ops without #console-log) still renders.
	for _, want := range []string{
		`Start the world to use the live console.`, `new EventSource(`,
		`action="/backup/detailworld"`, `Back up now`, `No backups yet.`,
	} {
		if !strings.Contains(body, want) {
			t.Fatalf("owner view missing %q in:\n%s", want, body)
		}
	}
	if strings.Contains(body, `id="console-log"`) {
		t.Fatal("stopped world should not render the live console box")
	}
}

func TestTailscalePeersWithoutLocalClient(t *testing.T) {
	// localClient is only set once tsnet actually comes up; before/without
	// that (as in every test, and briefly on real startup) this must
	// degrade to "no known IPs" rather than panic on a nil client.
	if ips := tailscalePeers(context.Background()); len(ips) != 0 {
		t.Fatalf("want empty map with no localClient, got %v", ips)
	}
}

func TestMintAuthKey(t *testing.T) {
	var gotAuth, gotBody string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v2/oauth/token":
			r.ParseForm()
			if r.Form.Get("client_id") != "cid" || r.Form.Get("client_secret") != "csecret" {
				http.Error(w, "bad creds", 401)
				return
			}
			w.Write([]byte(`{"access_token":"tok123"}`))
		case "/api/v2/tailnet/-/keys":
			gotAuth = r.Header.Get("Authorization")
			b, _ := io.ReadAll(r.Body)
			gotBody = string(b)
			w.Write([]byte(`{"key":"tskey-auth-minted"}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	orig := struct{ base, id, secret, tag string }{tsAPIBase, tsOAuthID, tsOAuthSecret, tsTag}
	t.Cleanup(func() {
		tsAPIBase, tsOAuthID, tsOAuthSecret, tsTag = orig.base, orig.id, orig.secret, orig.tag
	})
	tsAPIBase, tsOAuthID, tsOAuthSecret, tsTag = srv.URL, "cid", "csecret", "tag:test-worlds"

	key, err := mintAuthKey("myworld")
	if err != nil || key != "tskey-auth-minted" {
		t.Fatalf("mintAuthKey = %q, %v", key, err)
	}
	if gotAuth != "Bearer tok123" {
		t.Fatalf("keys call auth = %q", gotAuth)
	}
	for _, want := range []string{`"tag:test-worlds"`, `"preauthorized":true`, `"reusable":false`, `"homerealm world myworld"`} {
		if !strings.Contains(gotBody, want) {
			t.Fatalf("keys request body missing %s:\n%s", want, gotBody)
		}
	}
}

func TestMintAuthKeyNotConfigured(t *testing.T) {
	orig := struct{ id, secret string }{tsOAuthID, tsOAuthSecret}
	t.Cleanup(func() { tsOAuthID, tsOAuthSecret = orig.id, orig.secret })
	tsOAuthID, tsOAuthSecret = "", ""
	if key, err := mintAuthKey("w"); key != "" || err != nil {
		t.Fatalf("unconfigured mint = %q, %v; want empty and no error", key, err)
	}
}

func TestVersionParsing(t *testing.T) {
	logLine := []byte("[2026-08-29 17:47:00:405 INFO] Version: 1.26.45.01")
	if m := versionRe.FindSubmatch(logLine); m == nil || string(m[1]) != "1.26.45.01" {
		t.Fatalf("versionRe on log line = %v", m)
	}
	for _, c := range []struct {
		a, b string
		eq   bool
	}{
		{"1.26.44.3", "1.26.44.03", true}, // zero-padding differs between logs and zip names
		{"1.26.45", "1.26.45.01", true},   // shorter form must not read as an update
		{"1.26.44.3", "1.26.45.01", false},
		{"1.26.44", "1.27.44", false},
	} {
		if got := verEqual(c.a, c.b); got != c.eq {
			t.Fatalf("verEqual(%q, %q) = %v, want %v", c.a, c.b, got, c.eq)
		}
	}
}

func TestLatestBedrock(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Write([]byte(`{"result":{"links":[
			{"downloadType":"serverBedrockWindows","downloadUrl":"https://x/bedrock-server-1.26.45.01.zip"},
			{"downloadType":"serverBedrockLinux","downloadUrl":"https://x/bedrock-server-1.26.45.01.zip"}]}}`))
	}))
	defer srv.Close()
	orig := struct {
		url string
		val string
		at  time.Time
	}{bedrockLinksURL, bedrockLatestVal, bedrockLatestAt}
	t.Cleanup(func() { bedrockLinksURL, bedrockLatestVal, bedrockLatestAt = orig.url, orig.val, orig.at })
	bedrockLinksURL, bedrockLatestVal, bedrockLatestAt = srv.URL, "", time.Time{}

	if got := latestBedrock(); got != "1.26.45.01" {
		t.Fatalf("latestBedrock = %q", got)
	}
	// updateAvailable: equal (modulo padding) means no update; older means update.
	if got := updateAvailable("1.26.45.1"); got != "" {
		t.Fatalf("current version flagged for update: %q", got)
	}
	if got := updateAvailable("1.26.44.3"); got != "1.26.45.01" {
		t.Fatalf("stale version not flagged: %q", got)
	}
	if got := updateAvailable(""); got != "" {
		t.Fatalf("unknown running version must not flag an update: %q", got)
	}
}

func TestUpdateRouteAuth(t *testing.T) {
	mux := setupTest(t)
	as("kid@example.com", roleUser)
	post(mux, "/new", url.Values{"name": {"upworld"}})
	as("cousin@example.com", roleUser)
	if c := post(mux, "/update/upworld", nil); c != 403 {
		t.Fatalf("other user POST /update = %d, want 403", c)
	}
	as("kid@example.com", roleUser)
	if c := post(mux, "/update/upworld", nil); c != 302 {
		t.Fatalf("owner POST /update = %d, want 302", c)
	}
}

func TestBuildLabel(t *testing.T) {
	orig := struct{ commit, branch, pr string }{buildCommit, buildBranch, buildPR}
	t.Cleanup(func() { buildCommit, buildBranch, buildPR = orig.commit, orig.branch, orig.pr })

	buildCommit, buildBranch, buildPR = "", "", ""
	if got := buildLabel(); got != "" {
		t.Fatalf("no build info: got %q, want empty", got)
	}

	buildCommit, buildBranch, buildPR = "b76c2500f7a64d39bba101aa43441c76d02f7593", "main", ""
	got := string(buildLabel())
	if !strings.Contains(got, "b76c250") || strings.Contains(got, "main@") {
		t.Fatalf("main branch: got %q", got)
	}
	if !strings.Contains(got, `href="https://github.com/rosskukulinski/homerealm/commit/b76c2500f7a64d39bba101aa43441c76d02f7593"`) {
		t.Fatalf("commit link should use the full sha: got %q", got)
	}

	buildCommit, buildBranch, buildPR = "b76c2500f7a64d39bba101aa43441c76d02f7593", "console-stats-backups", "2"
	got = string(buildLabel())
	for _, want := range []string{"console-stats-backups@b76c250", "PR #2",
		`href="https://github.com/rosskukulinski/homerealm/pull/2"`} {
		if !strings.Contains(got, want) {
			t.Fatalf("feature branch + PR: got %q, missing %q", got, want)
		}
	}
}

func TestWorldDetailLANAddress(t *testing.T) {
	mux := setupTest(t)
	discovery = true
	t.Cleanup(func() { discovery = false })
	as("kid@example.com", roleUser)
	post(mux, "/new", url.Values{"name": {"lanworld"}})

	req := httptest.NewRequest("GET", "/world/lanworld", nil)
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	body := rec.Body.String()
	if strings.Contains(body, "LAN &lt;") {
		t.Fatalf("HomeAuto world should not show the generic LAN placeholder:\n%s", body)
	}
	ws := mustLoad(t)
	if ws[0].IP == "" {
		t.Fatal("expected an allocated macvlan IP")
	}
	if !strings.Contains(body, `data-copy="`+ws[0].IP+`"`) {
		t.Fatalf("expected a copyable real LAN address for %s, got:\n%s", ws[0].IP, body)
	}
}

func TestBackRedirectValidation(t *testing.T) {
	mux := setupTest(t)
	as("kid@example.com", roleUser)
	post(mux, "/new", url.Values{"name": {"redir"}})

	req := httptest.NewRequest("POST", "/stop/redir",
		strings.NewReader(url.Values{"back": {"/world/redir"}}.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	if loc := rec.Header().Get("Location"); rec.Code != 302 || loc != "/world/redir" {
		t.Fatalf("back to detail: code=%d loc=%q", rec.Code, loc)
	}

	for _, bad := range []string{"https://evil.example", "//evil.example", "/world/../etc", "/other"} {
		req := httptest.NewRequest("POST", "/stop/redir",
			strings.NewReader(url.Values{"back": {bad}}.Encode()))
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, req)
		if loc := rec.Header().Get("Location"); loc != "/" {
			t.Fatalf("back=%q redirected to %q, want /", bad, loc)
		}
	}
}

func TestCSRF(t *testing.T) {
	mux := setupTest(t)
	as("kid@example.com", roleUser)
	if c := post(mux, "/new", url.Values{"name": {"csrfworld"}}); c != 302 {
		t.Fatalf("same-origin create = %d, want 302", c)
	}

	// A browser tags a request forged from another site as cross-site; even
	// though the owner's identity is in scope, it must be rejected before it
	// can act — otherwise ambient Tailscale auth makes the browser a deputy.
	post := func(setHdr func(*http.Request)) int {
		req := httptest.NewRequest("POST", "/delete/csrfworld", nil)
		setHdr(req)
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, req)
		return rec.Code
	}
	if c := post(func(r *http.Request) { r.Header.Set("Sec-Fetch-Site", "cross-site") }); c != 403 {
		t.Fatalf("cross-site POST = %d, want 403", c)
	}
	if c := post(func(r *http.Request) { r.Header.Set("Origin", "https://evil.example") }); c != 403 {
		t.Fatalf("cross-origin POST = %d, want 403", c)
	}
	if findWorld(mustLoad(t), "csrfworld") == nil {
		t.Fatal("a blocked cross-site request must not have deleted the world")
	}

	// Same-origin requests (from the panel's own pages/JS) still go through,
	// whether tagged by Sec-Fetch-Site or by a matching Origin.
	if c := post(func(r *http.Request) { r.Header.Set("Sec-Fetch-Site", "same-origin") }); c != 302 {
		t.Fatalf("same-origin POST = %d, want 302", c)
	}
	as("kid@example.com", roleUser)
	if c := post(func(r *http.Request) { r.Header.Set("Origin", "http://example.com") }); c != 404 {
		// world already deleted above; 404 (not 403) proves CSRF let it through
		t.Fatalf("matching-Origin POST = %d, want 404 (passed CSRF, world gone)", c)
	}
}

func TestAPIWorldsFieldGating(t *testing.T) {
	mux := setupTest(t)
	as("kid@example.com", roleUser)
	post(mux, "/new", url.Values{"name": {"apiworld"}, "seed": {"sup3rseed"}})

	body := func() string {
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, httptest.NewRequest("GET", "/api/worlds", nil))
		return rec.Body.String()
	}

	// Anonymous reader (LAN visitor): no owner identity, no seed, no live ops.
	as("", roleReader)
	anon := body()
	for _, leak := range []string{`"owner"`, `"seed"`, `"cpu"`, `"mem"`, `"warn"`, "kid@example.com", "sup3rseed"} {
		if strings.Contains(anon, leak) {
			t.Fatalf("reader /api/worlds leaked %q:\n%s", leak, anon)
		}
	}
	for _, want := range []string{`"name":"apiworld"`, `"status"`, `"mode"`, `"port"`} {
		if !strings.Contains(anon, want) {
			t.Fatalf("reader /api/worlds missing %q:\n%s", want, anon)
		}
	}

	// Signed-in tailnet user: owner is surfaced; the seed still never is.
	as("kid@example.com", roleUser)
	authed := body()
	if !strings.Contains(authed, `"owner":"kid@example.com"`) {
		t.Fatalf("signed-in /api/worlds missing owner:\n%s", authed)
	}
	if strings.Contains(authed, `"seed"`) || strings.Contains(authed, "sup3rseed") {
		t.Fatalf("seed must never be exposed via the API:\n%s", authed)
	}
}

func mustRead(t *testing.T, path string) string {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// damagedWorlds creates worlds "one" and "two", then cuts the end off
// worlds.json, as an interrupted write would.
func damagedWorlds(t *testing.T) http.Handler {
	t.Helper()
	mux := setupTest(t)
	as("kid@example.com", roleUser)
	for _, n := range []string{"one", "two"} {
		if c := post(mux, "/new", url.Values{"name": {n}}); c != 302 {
			t.Fatalf("create %s = %d, want 302", n, c)
		}
	}
	b := mustRead(t, worldsFile)
	if err := os.WriteFile(worldsFile, []byte(b[:len(b)-3]), 0o644); err != nil {
		t.Fatal(err)
	}
	return mux
}

func TestDamagedManifestIsNeverOverwritten(t *testing.T) {
	mux := damagedWorlds(t)
	manifest, compose := mustRead(t, worldsFile), mustRead(t, composeFile)

	for _, p := range []string{"/new", "/clone/one", "/settings/one", "/delete/one",
		"/permission/one", "/start/one", "/stop/one", "/restart/one", "/update/one",
		"/backup/one", "/command/one"} {
		if c := post(mux, p, url.Values{"name": {"three"}, "newname": {"three"}}); c != 500 {
			t.Errorf("POST %s = %d, want 500", p, c)
		}
	}
	// ensureSidecar and updateWorld call regen without holding a loaded list.
	if err := regen(); err == nil {
		t.Error("regen must fail when worlds.json is damaged")
	}

	if got := mustRead(t, worldsFile); got != manifest {
		t.Errorf("worlds.json changed:\n%s", got)
	}
	if got := mustRead(t, composeFile); got != compose {
		t.Errorf("docker-compose.yml changed:\n%s", got)
	}
	if _, err := os.Stat(filepath.Join(dataDir, "three")); !os.IsNotExist(err) {
		t.Errorf("a refused create or clone left a data directory (err=%v)", err)
	}
	if _, err := os.Stat(filepath.Join(dataDir, "one")); err != nil {
		t.Errorf("a refused delete touched world data: %v", err)
	}
}

func TestDamagedManifestIsReported(t *testing.T) {
	mux := damagedWorlds(t)
	fetch := func(path string) (int, string) {
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, httptest.NewRequest("GET", path, nil))
		return rec.Code, rec.Body.String()
	}

	code, body := fetch("/")
	if code != 500 || !strings.Contains(body, "worlds.json") {
		t.Errorf("GET / = %d, want a 500 naming worlds.json:\n%s", code, body)
	}
	for _, bad := range []string{"No worlds yet", `id="newbtn"`, dataDir} {
		if strings.Contains(body, bad) {
			t.Errorf("GET / must not contain %q", bad)
		}
	}

	code, body = fetch("/api/worlds")
	var e struct{ Error string }
	if err := json.Unmarshal([]byte(body), &e); code != 500 || err != nil || e.Error == "" {
		t.Errorf("GET /api/worlds = %d %q, want a 500 with a JSON error", code, body)
	}
	if strings.Contains(body, dataDir) {
		t.Errorf("GET /api/worlds leaked a server path: %s", body)
	}

	if code, _ = fetch("/world/one"); code != 500 {
		t.Errorf("GET /world/one = %d, want 500", code)
	}
}

func TestMissingManifestIsEmpty(t *testing.T) {
	mux := setupTest(t)
	as("kid@example.com", roleUser)
	if ws, err := load(); err != nil || len(ws) != 0 {
		t.Fatalf("load with no file = %v, %v; want empty and no error", ws, err)
	}
	if c := get(mux, "/"); c != 200 {
		t.Fatalf("GET / = %d, want 200", c)
	}
	if c := post(mux, "/new", url.Values{"name": {"first"}}); c != 302 {
		t.Fatalf("first POST /new = %d, want 302", c)
	}
	if ws := mustLoad(t); len(ws) != 1 || ws[0].Name != "first" {
		t.Fatalf("after first create: %+v", ws)
	}
}

func TestLoadReadError(t *testing.T) {
	setupTest(t)
	if err := os.Mkdir(worldsFile, 0o755); err != nil { // exists, but can't be read as a file
		t.Fatal(err)
	}
	if ws, err := load(); err == nil {
		t.Fatalf("load of an unreadable file = %v, want an error", ws)
	}
	// The rename fails too; the temp file must not be left behind.
	if err := save([]world{{Name: "w"}}); err == nil {
		t.Fatal("save over a directory must fail")
	}
	if left, _ := filepath.Glob(filepath.Join(dataDir, ".worlds.json.tmp-*")); len(left) != 0 {
		t.Fatalf("temp files left behind: %v", left)
	}
}

func TestSaveKeepsFileMode(t *testing.T) {
	setupTest(t)
	check := func(want os.FileMode) {
		t.Helper()
		if err := save([]world{{Name: "w"}}); err != nil {
			t.Fatal(err)
		}
		fi, err := os.Stat(worldsFile)
		if err != nil || fi.Mode().Perm() != want {
			t.Fatalf("mode = %v (err=%v), want %v", fi.Mode().Perm(), err, want)
		}
	}
	check(0o644) // new file
	if err := os.Chmod(worldsFile, 0o640); err != nil {
		t.Fatal(err)
	}
	check(0o640) // existing file
}

func TestFailedSaveIsReported(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root ignores directory permissions")
	}
	mux := setupTest(t)
	// Keep the manifest in its own directory, so it alone can be made
	// unwritable while world data and the compose file stay writable.
	state := filepath.Join(dataDir, "state")
	if err := os.Mkdir(state, 0o755); err != nil {
		t.Fatal(err)
	}
	worldsFile = filepath.Join(state, "worlds.json")
	as("kid@example.com", roleUser)
	if c := post(mux, "/new", url.Values{"name": {"one"}}); c != 302 {
		t.Fatalf("create = %d, want 302", c)
	}
	// A directory that was there before a clone is not the clone's to remove.
	if err := os.Mkdir(filepath.Join(dataDir, "leftover"), 0o755); err != nil {
		t.Fatal(err)
	}
	manifest, compose := mustRead(t, worldsFile), mustRead(t, composeFile)
	if err := os.Chmod(state, 0o555); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.Chmod(state, 0o755) })

	for _, c := range []struct {
		path string
		form url.Values
	}{
		{"/new", url.Values{"name": {"two"}}},
		{"/settings/one", url.Values{"mode": {"creative"}}},
		{"/clone/one", url.Values{"newname": {"two"}}},
		{"/clone/one", url.Values{"newname": {"leftover"}}},
		{"/delete/one", nil},
	} {
		if code := post(mux, c.path, c.form); code != 500 {
			t.Errorf("POST %s %v = %d, want 500", c.path, c.form, code)
		}
	}
	if got := mustRead(t, worldsFile); got != manifest {
		t.Errorf("worlds.json changed:\n%s", got)
	}
	if got := mustRead(t, composeFile); got != compose {
		t.Errorf("docker-compose.yml changed:\n%s", got)
	}
	for name, want := range map[string]bool{"one": true, "leftover": true, "two": false} {
		if _, err := os.Stat(filepath.Join(dataDir, name)); (err == nil) != want {
			t.Errorf("data directory %q exists = %v, want %v", name, err == nil, want)
		}
	}
}

func TestFailedRegenIsReported(t *testing.T) {
	mux := setupTest(t)
	as("kid@example.com", roleUser)
	post(mux, "/new", url.Values{"name": {"one"}})
	composeFile = filepath.Join(dataDir, "missing", "docker-compose.yml")
	for _, p := range []string{"/new", "/settings/one", "/update/one", "/clone/one", "/delete/one"} {
		if c := post(mux, p, url.Values{"name": {"two"}, "newname": {"three"}}); c != 500 {
			t.Errorf("POST %s = %d, want 500", p, c)
		}
	}
}
