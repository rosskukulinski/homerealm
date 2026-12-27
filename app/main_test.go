package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"
)

var realStartDocker = startDocker

// TestMain cuts the whole suite off from the machine it runs on: no docker,
// no outside requests, and no goroutines that outlive the test that started
// them. Everything here holds even for a test that skips setupTest.
func TestMain(m *testing.M) {
	startDocker = func(context.Context, []string, io.Writer, io.Writer, ...string) (func() error, error) {
		return nil, errors.New("docker is disabled in tests; use stubDocker")
	}
	bedrockLinksURL = "http://127.0.0.1:1" // nothing listens here
	tsAuthKey, tsOAuthID, tsOAuthSecret = "", "", ""
	background = func(f func()) { f() }
	gameruleRetryDelay = 0
	os.Exit(m.Run())
}

// fakeDocker stands in for the docker CLI, recording every command.
type fakeDocker struct {
	mu    sync.Mutex
	calls []string   // arguments joined with spaces
	envs  [][]string // extraEnv of the matching call
}

// stubDocker replaces docker until the test ends. reply maps a command to its
// output and exit error; exec.ErrNotFound means docker couldn't be launched.
func stubDocker(t testing.TB, reply func(cmd string) (string, error)) *fakeDocker {
	t.Helper()
	d := &fakeDocker{}
	orig := startDocker
	t.Cleanup(func() { startDocker = orig })
	startDocker = func(_ context.Context, env []string, stdout, _ io.Writer, args ...string) (func() error, error) {
		cmd := strings.Join(args, " ")
		d.mu.Lock()
		d.calls, d.envs = append(d.calls, cmd), append(d.envs, env)
		d.mu.Unlock()
		out, err := reply(cmd)
		if errors.Is(err, exec.ErrNotFound) {
			return nil, err
		}
		// Written from wait, not here: the console reads from an unbuffered
		// pipe that has no reader until the command has started.
		return func() error {
			if stdout != nil {
				io.WriteString(stdout, out)
			}
			return err
		}, nil
	}
	return d
}

// noContainers is docker with nothing created: lookups fail, the rest works.
func noContainers(cmd string) (string, error) {
	verb, _, _ := strings.Cut(cmd, " ")
	if slices.Contains([]string{"inspect", "logs", "exec"}, verb) {
		return "", errors.New("exit status 1")
	}
	return "", nil
}

// healthyWorlds is docker with every world up, joinable and on the tailnet.
func healthyWorlds(cmd string) (string, error) {
	switch {
	case strings.HasPrefix(cmd, "inspect -f {{.State.Status}}|{{.RestartCount}}"):
		return "running|0|2026-01-01T00:00:00Z\n", nil
	case strings.HasPrefix(cmd, "inspect -f"):
		return "running|2026-01-01T00:00:00Z\n", nil
	case strings.HasPrefix(cmd, "logs"):
		return "Version: 1.26.45.01\nServer started.\n", nil
	case strings.Contains(cmd, "tailscale status"):
		return `{"BackendState":"Running"}`, nil
	}
	return "", nil
}

func setupTest(t testing.TB) http.Handler {
	t.Helper()
	stubDocker(t, noContainers)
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

func TestParsePlayers(t *testing.T) {
	for _, c := range []struct {
		name, logs string
		want       map[string]string
	}{
		{"normal", "[INFO] Player connected: Steve, xuid: 2535400000000001\n[INFO] Player connected: Alex Two, xuid: 2535400000000002, pfid: ab\n",
			map[string]string{"2535400000000001": "Steve", "2535400000000002": "Alex Two"}},
		{"cut-off line", "Player connected: a\nPlayer connected: b, xuid: 123456", map[string]string{"123456": "b"}},
		{"cut-off CRLF line", "Player connected: a\r\nPlayer connected: b, xuid: 123456\r\n", map[string]string{"123456": "b"}},
		{"renamed player", "Player connected: old, xuid: 123456\nPlayer connected: new, xuid: 123456\n", map[string]string{"123456": "new"}},
		{"no players", "Server started.\n", map[string]string{}},
	} {
		if got := parsePlayers(c.logs); !maps.Equal(got, c.want) {
			t.Errorf("%s: parsePlayers = %q, want %q", c.name, got, c.want)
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

// permWorld creates a world owned by the requester and returns the path of its
// permissions.json, which doesn't exist yet.
func permWorld(t *testing.T, mux http.Handler) string {
	t.Helper()
	as("kid@example.com", roleUser)
	if c := post(mux, "/new", url.Values{"name": {"permworld"}}); c != 302 {
		t.Fatalf("POST /new = %d, want 302", c)
	}
	return filepath.Join(dataDir, "permworld", "permissions.json")
}

func setLevel(mux http.Handler, xuid, level string) int {
	return post(mux, "/permission/permworld", url.Values{"xuid": {xuid}, "level": {level}})
}

func readFile(t *testing.T, path string) string {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func TestMissingPermissionsMeansEveryoneIsMember(t *testing.T) {
	mux := setupTest(t)
	path := permWorld(t, mux)
	os.WriteFile(filepath.Join(dataDir, "permworld", "players_seen.json"), []byte(`{"11111":"Steve"}`), 0o644)

	players, err := playersOf("permworld")
	if err != nil || len(players) != 1 || players[0].Level != "member" {
		t.Fatalf("playersOf with no file = %+v, %v; want Steve as member", players, err)
	}
	for _, s := range [][2]string{{"11111", "operator"}, {"22222", "visitor"}, {"11111", "member"}} {
		if c := setLevel(mux, s[0], s[1]); c != 302 {
			t.Fatalf("set %s to %s = %d, want 302", s[0], s[1], c)
		}
	}
	ps, err := permissions("permworld")
	if err != nil || len(ps) != 1 || ps["22222"] != "visitor" {
		t.Fatalf("permissions = %v, %v; want only 22222 as visitor", ps, err)
	}
	if c := setLevel(mux, "22222", "member"); c != 302 {
		t.Fatalf("clear last entry = %d, want 302", c)
	}
	if got := readFile(t, path); got != "[]" {
		t.Fatalf("emptied file = %q, want []", got)
	}
}

func TestDamagedPermissionsAreNeverOverwritten(t *testing.T) {
	mux := setupTest(t)
	path := permWorld(t, mux)
	os.WriteFile(filepath.Join(dataDir, "permworld", "players_seen.json"), []byte(`{"11111":"Steve"}`), 0o644)
	setLevel(mux, "11111", "operator")
	setLevel(mux, "22222", "visitor")
	good := readFile(t, path)

	for name, damaged := range map[string]string{"truncated": good[:len(good)-3], "empty": ""} {
		if err := os.WriteFile(path, []byte(damaged), 0o644); err != nil {
			t.Fatal(err)
		}
		for _, level := range []string{"operator", "member"} {
			req := httptest.NewRequest("POST", "/permission/permworld",
				strings.NewReader(url.Values{"xuid": {"33333"}, "level": {level}}.Encode()))
			req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
			rec := httptest.NewRecorder()
			mux.ServeHTTP(rec, req)
			if rec.Code != 500 {
				t.Errorf("%s: set %s = %d, want 500", name, level, rec.Code)
			}
			if strings.Contains(rec.Body.String(), dataDir) {
				t.Errorf("%s: response leaks a host path: %s", name, rec.Body)
			}
			if got := readFile(t, path); got != damaged {
				t.Errorf("%s: file changed to %q, want %q", name, got, damaged)
			}
		}

		if players, err := playersOf("permworld"); err == nil || len(players) != 1 || players[0].Level != "" {
			t.Errorf("%s: playersOf = %+v, %v; want Steve with no level and an error", name, players, err)
		}

		// The page still renders, but doesn't claim to know anyone's level.
		for _, rl := range []role{roleUser, roleReader} {
			as("kid@example.com", rl)
			rec := httptest.NewRecorder()
			mux.ServeHTTP(rec, httptest.NewRequest("GET", "/world/permworld", nil))
			body := rec.Body.String()
			if rec.Code != 200 || !strings.Contains(body, "permission levels are unknown") ||
				!strings.Contains(body, "Steve") || strings.Contains(body, `action="/permission/`) {
				t.Errorf("%s: %s view = %d, want 200 with a notice and no permission form:\n%s", name, rl, rec.Code, body)
			}
		}
		as("kid@example.com", roleUser)
	}
}

func TestUnreadablePermissionsAreNeverOverwritten(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root ignores file permissions")
	}
	mux := setupTest(t)
	path := permWorld(t, mux)
	setLevel(mux, "11111", "operator")
	before := readFile(t, path)

	if err := os.Chmod(path, 0); err != nil {
		t.Fatal(err)
	}
	if c := setLevel(mux, "22222", "visitor"); c != 500 {
		t.Errorf("set with an unreadable file = %d, want 500", c)
	}
	if err := os.Chmod(path, 0o644); err != nil {
		t.Fatal(err)
	}
	if got := readFile(t, path); got != before {
		t.Fatalf("file changed to %q, want %q", got, before)
	}
}

func TestFailedPermissionWriteIsReported(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root ignores directory permissions")
	}
	mux := setupTest(t)
	path := permWorld(t, mux)
	setLevel(mux, "11111", "operator")
	before := readFile(t, path)

	dir := filepath.Dir(path)
	os.Chmod(dir, 0o555)
	t.Cleanup(func() { os.Chmod(dir, 0o775) })
	if c := setLevel(mux, "22222", "visitor"); c != 500 {
		t.Fatalf("set with an unwritable directory = %d, want 500", c)
	}
	if got := readFile(t, path); got != before {
		t.Fatalf("file changed to %q, want %q", got, before)
	}
}

func TestWriteFileAtomicKeepsOwnerAndMode(t *testing.T) {
	path := filepath.Join(t.TempDir(), "permissions.json")
	check := func(content string, mode os.FileMode, uid, gid int) {
		t.Helper()
		if err := writeFileAtomic(path, []byte(content)); err != nil {
			t.Fatal(err)
		}
		if got := readFile(t, path); got != content {
			t.Fatalf("content = %q, want %q", got, content)
		}
		fi, err := os.Stat(path)
		if err != nil {
			t.Fatal(err)
		}
		st := fi.Sys().(*syscall.Stat_t)
		if fi.Mode().Perm() != mode || int(st.Uid) != uid || int(st.Gid) != gid {
			t.Fatalf("mode %o owner %d:%d, want %o %d:%d", fi.Mode().Perm(), st.Uid, st.Gid, mode, uid, gid)
		}
		if left, _ := filepath.Glob(filepath.Join(filepath.Dir(path), ".*.tmp-*")); len(left) != 0 {
			t.Fatalf("temp files left behind: %v", left)
		}
	}

	if err := writeFileAtomic(path, []byte("new")); err != nil {
		t.Fatal(err)
	}
	fi, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	st := fi.Sys().(*syscall.Stat_t)
	uid, gid := int(st.Uid), int(st.Gid)
	check("first", 0o644, uid, gid)

	// Only root can give a file away, so other users can only check the mode.
	if os.Geteuid() == 0 {
		uid, gid = 1000, 100
		if err := os.Chown(path, uid, gid); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Chmod(path, 0o660); err != nil {
		t.Fatal(err)
	}
	check("second", 0o660, uid, gid)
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

// The docker commands ensureSidecar and applyGamerules issue for world "w".
const (
	sidecarExists = "inspect ts-w"
	sidecarState  = "inspect -f {{.State.Status}}|{{.RestartCount}}|{{.State.StartedAt}} ts-w"
	sidecarLogin  = "exec ts-w tailscale status --json --peers=false"
	worldState    = "inspect -f {{.State.Status}}|{{.State.StartedAt}} mc-w"
	worldLogs     = "logs --since 2026-01-01T00:00:00Z mc-w"
)

func composeUpCmd() string {
	return "compose -p homerealm-worlds -f " + composeFile + " up -d ts-w mc-w"
}

func wantCalls(t *testing.T, d *fakeDocker, want ...string) {
	t.Helper()
	if !slices.Equal(d.calls, want) {
		t.Fatalf("docker calls:\n  %s\nwant:\n  %s",
			strings.Join(d.calls, "\n  "), strings.Join(want, "\n  "))
	}
}

func TestEnsureSidecar(t *testing.T) {
	loggedOut := func(cmd string) (string, error) {
		if cmd == sidecarLogin {
			return `{"BackendState":"NeedsLogin"}`, nil
		}
		return healthyWorlds(cmd)
	}
	for _, c := range []struct {
		name    string
		reply   func(string) (string, error)
		authKey string
		checks  []string
		heals   bool
	}{
		{"missing sidecar is created", noContainers, "", []string{sidecarExists}, true},
		{"healthy sidecar is left alone", healthyWorlds, "tskey", []string{sidecarExists, sidecarState, sidecarLogin}, false},
		{"logged-out sidecar is recreated", loggedOut, "tskey", []string{sidecarExists, sidecarState, sidecarLogin}, true},
		{"logged-out sidecar without a key source is left alone", loggedOut, "", []string{sidecarExists, sidecarState, sidecarLogin}, false},
	} {
		t.Run(c.name, func(t *testing.T) {
			setupTest(t)
			if err := save([]world{defaultWorld("w", 19132, "", "survival")}); err != nil {
				t.Fatal(err)
			}
			tsAuthKey = c.authKey
			t.Cleanup(func() { tsAuthKey = "" })
			d := stubDocker(t, c.reply)

			if err := ensureSidecar("w"); err != nil {
				t.Fatal(err)
			}

			want := c.checks
			if c.heals {
				want = append(want, composeUpCmd())
			}
			wantCalls(t, d, want...)
			if _, err := os.Stat(filepath.Join(tsStateRoot, "w")); err != nil {
				t.Fatalf("sidecar state dir: %v", err)
			}
			b, _ := os.ReadFile(composeFile)
			if got := strings.Contains(string(b), "container_name: ts-w"); got != c.heals {
				t.Fatalf("compose file defines the sidecar = %v, want %v", got, c.heals)
			}
		})
	}
}

// A minted key must reach compose through the environment, never the arguments.
func TestEnsureSidecarMintedKey(t *testing.T) {
	setupTest(t)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Write([]byte(`{"access_token":"tok","key":"tskey-minted"}`))
	}))
	defer srv.Close()
	origBase := tsAPIBase
	t.Cleanup(func() { tsAPIBase, tsOAuthID, tsOAuthSecret = origBase, "", "" })
	tsAPIBase, tsOAuthID, tsOAuthSecret = srv.URL, "cid", "csecret"
	d := stubDocker(t, noContainers)

	if err := ensureSidecar("w"); err != nil {
		t.Fatal(err)
	}

	wantCalls(t, d, sidecarExists, composeUpCmd())
	if got := d.envs[1]; !slices.Equal(got, []string{"TS_AUTHKEY=tskey-minted"}) {
		t.Fatalf("compose extra env = %v", got)
	}
}

func TestStartRestart(t *testing.T) {
	for path, lifecycle := range map[string]string{
		"/start/w":   "start ts-w mc-w",
		"/restart/w": "restart mc-w",
	} {
		t.Run(path, func(t *testing.T) {
			mux := setupTest(t)
			wd := defaultWorld("w", 19132, "", "survival")
			wd.Owner, wd.KeepInv = "kid@example.com", true
			if err := save([]world{wd}); err != nil {
				t.Fatal(err)
			}
			d := stubDocker(t, healthyWorlds)

			as("cousin@example.com", roleUser)
			if c := post(mux, path, nil); c != 403 {
				t.Fatalf("other user = %d, want 403", c)
			}
			wantCalls(t, d) // a refused request must not touch docker

			as("kid@example.com", roleUser)
			if c := post(mux, path, nil); c != 302 {
				t.Fatalf("owner = %d, want 302", c)
			}
			wantCalls(t, d, sidecarExists, sidecarState, sidecarLogin,
				lifecycle, worldState, worldLogs,
				"exec mc-w send-command gamerule playersleepingpercentage 100",
				"exec mc-w send-command gamerule keepinventory true",
				"exec mc-w send-command gamerule mobgriefing true",
				"exec mc-w send-command gamerule showcoordinates false")
		})
	}
}

// If the sidecar can't be written to the compose file, the world is left alone.
func TestStartRestartFailedRegen(t *testing.T) {
	for _, path := range []string{"/start/w", "/restart/w"} {
		t.Run(path, func(t *testing.T) {
			mux := setupTest(t)
			as("kid@example.com", roleUser)
			if err := save([]world{{Name: "w", Owner: "kid@example.com"}}); err != nil {
				t.Fatal(err)
			}
			composeFile = filepath.Join(dataDir, "missing", "docker-compose.yml")
			d := stubDocker(t, noContainers)
			if c := post(mux, path, nil); c != 500 {
				t.Fatalf("got %d, want 500", c)
			}
			wantCalls(t, d, sidecarExists)
		})
	}
}

func TestConsoleStream(t *testing.T) {
	mux := setupTest(t)
	as("kid@example.com", roleUser)
	if err := save([]world{{Name: "w", Owner: "kid@example.com"}}); err != nil {
		t.Fatal(err)
	}

	d := stubDocker(t, func(string) (string, error) { return "one\r\ntwo\n", nil })
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest("GET", "/console/w", nil))
	if got := rec.Body.String(); rec.Code != 200 || got != "data: one\n\ndata: two\n\n" {
		t.Fatalf("console = %d %q", rec.Code, got)
	}
	wantCalls(t, d, "logs -f --tail 200 mc-w")

	stubDocker(t, func(string) (string, error) { return "", exec.ErrNotFound })
	if c := get(mux, "/console/w"); c != 502 {
		t.Fatalf("console without docker = %d, want 502", c)
	}
}

// TestStartDocker runs the real launcher against a script named docker, with
// PATH holding nothing else, so an installed docker can't be picked up.
func TestStartDocker(t *testing.T) {
	dir := t.TempDir()
	script := "#!/bin/sh\necho \"$# $2 $HR_INHERITED $TS_AUTHKEY\"\necho oops >&2\nexit 3\n"
	if err := os.WriteFile(filepath.Join(dir, "docker"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir)
	t.Setenv("HR_INHERITED", "inherited")
	t.Setenv("TS_AUTHKEY", "static")
	orig := startDocker
	t.Cleanup(func() { startDocker = orig })
	startDocker = realStartDocker

	out, err := dockerOutput("a", "b c")
	if string(out) != "2 b c inherited static\n" || err == nil || err.Error() != "exit status 3" {
		t.Fatalf("dockerOutput = %q, %v", out, err)
	}
	out, err = dockerCombined([]string{"TS_AUTHKEY=minted"}, "a", "b c")
	if string(out) != "2 b c inherited minted\noops\n" || err == nil {
		t.Fatalf("dockerCombined = %q, %v", out, err)
	}

	t.Setenv("PATH", t.TempDir())
	if err := dockerRun(nil, nil, nil, "ps"); !errors.Is(err, exec.ErrNotFound) {
		t.Fatalf("missing docker = %v, want exec.ErrNotFound", err)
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

func TestSaveKeepsFileOwner(t *testing.T) {
	setupTest(t)
	if err := save([]world{{Name: "w"}}); err != nil {
		t.Fatal(err)
	}
	owner := func() (uid, gid int) {
		t.Helper()
		fi, err := os.Stat(worldsFile)
		if err != nil {
			t.Fatal(err)
		}
		st := fi.Sys().(*syscall.Stat_t)
		return int(st.Uid), int(st.Gid)
	}
	uid, gid := owner()
	changed := false
	if os.Geteuid() == 0 {
		uid, gid = 1000, 100
		changed = os.Chown(worldsFile, uid, gid) == nil
	} else {
		// Only root can give a file away, but anyone can move their own file
		// to another group they belong to.
		groups, _ := os.Getgroups()
		for _, g := range groups {
			if g != gid && os.Chown(worldsFile, -1, g) == nil {
				gid, changed = g, true
				break
			}
		}
	}
	if !changed {
		t.Skip("no other owner or group available to give the file")
	}
	if err := save([]world{{Name: "w2"}}); err != nil {
		t.Fatal(err)
	}
	if u, g := owner(); u != uid || g != gid {
		t.Fatalf("owner = %d:%d after save, want %d:%d", u, g, uid, gid)
	}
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
