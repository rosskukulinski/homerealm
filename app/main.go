// homerealm — a self-hosted, Realm-style panel for Minecraft Bedrock worlds,
// Tailscale-native.
//
// The panel is a tsnet application: it joins your tailnet as its own node
// (no tailscaled needed on the host) and serves HTTP/HTTPS there directly.
// Each world runs as its own itzg/minecraft-bedrock-server container wrapped
// in a tailscale/tailscale sidecar, so every world is its own tailnet node
// (mc-<name>) answering on the default Bedrock port.
//
// Configuration is via environment variables (see README / .env.example).
// There is no login of its own: requests are authorized by Tailscale identity
// (WhoIs) into three tiers — admins (PANEL_ADMINS) manage everything, other
// tailnet users create worlds and manage their own, everyone else (LAN
// listener, tagged nodes) is read-only.
package main

import (
	"archive/tar"
	"bufio"
	"bytes"
	"compress/gzip"
	"context"
	"embed"
	"encoding/json"
	"errors"
	"fmt"
	"hash/fnv"
	"html/template"
	"image"
	"image/color"
	"image/png"
	"io"
	"io/fs"
	"log"
	"maps"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"tailscale.com/client/local"
	"tailscale.com/tsnet"
)

const appVersion = "0.4.1"

// Set via -ldflags -X at build time (see Dockerfile); empty when built
// plainly (e.g. `go run .`), in which case buildLabel renders nothing.
var (
	buildCommit = ""
	buildBranch = ""
	buildPR     = ""
)

// buildLabel renders a small, clickable "what's actually running" marker for
// the footer — the branch/commit/PR a build came from, distinct from the
// human-assigned appVersion, which doesn't change on every commit.
func buildLabel() template.HTML {
	if buildCommit == "" {
		return ""
	}
	short := buildCommit
	if len(short) > 7 {
		short = short[:7]
	}
	label := template.HTMLEscapeString(short)
	if buildBranch != "" && buildBranch != "main" {
		label = template.HTMLEscapeString(buildBranch) + "@" + label
	}
	html := fmt.Sprintf(`<a href="https://github.com/rosskukulinski/homerealm/commit/%s">%s</a>`,
		template.HTMLEscapeString(buildCommit), label)
	if buildPR != "" {
		html += fmt.Sprintf(` (<a href="https://github.com/rosskukulinski/homerealm/pull/%s">PR #%s</a>)`,
			template.HTMLEscapeString(buildPR), template.HTMLEscapeString(buildPR))
	}
	return template.HTML(html)
}

// ---------- configuration ----------
var (
	dataDir  = getenv("DATA_DIR", "/data") // inside this container
	hostData = getenv("HOST_DATA_DIR", "/volume1/docker/homerealm")
	puid     = getenv("PUID", "1000")
	pgid     = getenv("PGID", "100")

	panelPort = getenvInt("PANEL_PORT", 8090) // LAN listener (optional)
	panelLAN  = getenvBool("PANEL_LISTEN_LAN", true)
	basePort  = getenvInt("BASE_PORT", 19132) // first world's LAN UDP port

	tsHostname   = getenv("TS_HOSTNAME", "homerealm") // panel's tailnet name
	tsAuthKey    = os.Getenv("TS_AUTHKEY")            // static fallback; prefer the OAuth client below
	bedrockImage = getenv("BEDROCK_IMAGE", "itzg/minecraft-bedrock-server:latest")

	// Tailscale API OAuth client (auth_keys scope, restricted to tsTag).
	// When set, the panel mints a fresh single-use, pre-authorized, tagged
	// auth key for each world sidecar — the admin never handles keys, world
	// nodes belong to the tag rather than a user, and nothing expires.
	tsOAuthID      = os.Getenv("TS_OAUTH_CLIENT_ID")
	tsOAuthSecret  = os.Getenv("TS_OAUTH_CLIENT_SECRET")
	tsTag          = getenv("TS_TAG", "tag:homerealm")
	tsAPIBase      = getenv("TS_API_BASE", "https://api.tailscale.com") // a var so tests can point at a fake
	tailscaleImage = getenv("TAILSCALE_IMAGE", "tailscale/tailscale:latest")

	// Optional LAN auto-discovery (macvlan): each world also gets its own LAN
	// IP on the default Bedrock port so consoles/tablets without Tailscale
	// list it under "LAN Games".
	discovery      = getenvBool("DISCOVERY_ENABLED", false)
	macvlanNetwork = getenv("MACVLAN_NETWORK", "mcnet")
	worldIPPrefix  = getenv("WORLD_IP_PREFIX", "192.168.1.")
	worldIPFirst   = getenvInt("WORLD_IP_FIRST", 250)
	worldIPLast    = getenvInt("WORLD_IP_LAST", 254)

	backupKeep = getenvInt("BACKUP_KEEP", 10) // backups retained per world
)

const project = "homerealm-worlds" // compose project name

var (
	worldsFile  = filepath.Join(dataDir, "worlds.json")
	composeFile = filepath.Join(dataDir, "docker-compose.yml")
	tsStateRoot = filepath.Join(dataDir, "_tailscale")
)

var (
	diffs = []string{"peaceful", "easy", "normal", "hard"}
	modes = []string{"survival", "creative", "adventure"}
	perms = []string{"visitor", "member", "operator"}

	nameRe = regexp.MustCompile(`^[a-z0-9-]{1,20}$`)
	xuidRe = regexp.MustCompile(`^\d{5,20}$`)
)

type preset struct {
	Key, Label, Icon, Mode, Difficulty string
	Cheats                             bool
}

var presets = []preset{
	{"survival-easy", "Survival (easy)", "⚔️", "survival", "easy", false},
	{"survival-peaceful", "Peaceful survival", "🕊️", "survival", "peaceful", false},
	{"survival-hard", "Hard survival", "💀", "survival", "hard", false},
	{"creative", "Creative sandbox", "🪄", "creative", "peaceful", true},
	{"adventure", "Adventure", "🧭", "adventure", "normal", false},
}

func modeIcon(m string) string {
	switch m {
	case "survival":
		return "⚔️"
	case "creative":
		return "🪄"
	case "adventure":
		return "🧭"
	}
	return "🌍"
}

func diffIcon(d string) string {
	switch d {
	case "peaceful":
		return "🕊️"
	case "easy":
		return "🌤️"
	case "normal":
		return "⛅"
	case "hard":
		return "💀"
	}
	return ""
}

// ---------- model ----------
type world struct {
	Name              string `json:"name"`
	Port              int    `json:"port"`
	Mode              string `json:"mode"`
	IP                string `json:"ip,omitempty"`    // macvlan LAN IP (discovery)
	Owner             string `json:"owner,omitempty"` // tailnet login of the creator
	Difficulty        string `json:"difficulty"`
	Cheats            bool   `json:"cheats"`
	MaxPlayers        int    `json:"max_players"`
	ViewDistance      int    `json:"view_distance"`
	Seed              string `json:"seed"`
	LevelType         string `json:"level_type"`
	DefaultPermission string `json:"default_permission"`

	// Family-friendly world toggles, applied as gamerules once the server is
	// up (they live in the world save, not server.properties). false = the
	// vanilla behavior, so worlds from before these fields existed change
	// nothing.
	OneSleep   bool `json:"one_sleep,omitempty"`        // one player sleeping skips the night
	KeepInv    bool `json:"keep_inventory,omitempty"`   // no item scatter on death
	NoMobGrief bool `json:"no_mob_grief,omitempty"`     // creepers etc. can't break builds
	ShowCoords bool `json:"show_coordinates,omitempty"` // coordinates on screen
}

func defaultWorld(name string, port int, ip, mode string) world {
	return world{Name: name, Port: port, Mode: mode, IP: ip,
		Difficulty: "easy", MaxPlayers: 10, ViewDistance: 10,
		LevelType: "DEFAULT", DefaultPermission: "member"}
}

var mu sync.Mutex // serializes mutations of worlds.json + compose state

// load reads the manifest. Only a missing file means "no worlds yet"; any
// other failure is an error, because a caller that mistook a damaged file for
// an empty list would overwrite every world's record on its next save.
func load() ([]world, error) {
	b, err := os.ReadFile(worldsFile)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var ws []world
	if err := json.Unmarshal(b, &ws); err != nil {
		return nil, fmt.Errorf("parse %s: %w", worldsFile, err)
	}
	return ws, nil
}

// save replaces the manifest atomically (temp file + rename), so a crash or
// full disk leaves the old file intact and load, which many handlers call
// without holding mu, never sees a half-written one.
func save(ws []world) error {
	mode := fs.FileMode(0o644)
	if fi, err := os.Stat(worldsFile); err == nil {
		mode = fi.Mode().Perm()
	}
	b, _ := json.MarshalIndent(ws, "", " ")
	f, err := os.CreateTemp(filepath.Dir(worldsFile), ".worlds.json.tmp-*")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name()) // no-op once renamed
	_, err = f.Write(b)
	if err == nil {
		err = f.Chmod(mode) // CreateTemp makes it 0600
	}
	if err == nil {
		err = f.Sync()
	}
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err == nil {
		err = os.Rename(f.Name(), worldsFile)
	}
	return err
}

const (
	loadFailed  = "worlds.json can't be read, so nothing was changed — repair or restore the file (details in the panel log)"
	saveFailed  = "worlds.json couldn't be saved, so the change was not made (details in the panel log)"
	regenFailed = "docker-compose.yml couldn't be updated, so containers may not match the world list (details in the panel log)"
)

// stateError reports a manifest/compose failure as a 500. The underlying
// error goes only to the log: the LAN listener is unauthenticated.
func stateError(w http.ResponseWriter, msg string, err error) {
	log.Printf("%s: %v", msg, err)
	http.Error(w, msg, 500)
}

// ---------- docker ----------

// startDocker launches one docker CLI command; the returned wait blocks until
// it exits. Every docker call in the panel goes through here. extraEnv is
// added to the panel's own environment, and output on a nil stream is
// discarded. A var so tests can stand in for docker: they must never reach
// the real one, because real deployments use the same compose project.
var startDocker = func(ctx context.Context, extraEnv []string, stdout, stderr io.Writer, args ...string) (wait func() error, err error) {
	cmd := exec.CommandContext(ctx, "docker", args...)
	if extraEnv != nil {
		cmd.Env = append(os.Environ(), extraEnv...)
	}
	cmd.Stdout, cmd.Stderr = stdout, stderr
	if err := cmd.Start(); err != nil {
		return nil, err
	}
	return cmd.Wait, nil
}

func dockerRun(extraEnv []string, stdout, stderr io.Writer, args ...string) error {
	wait, err := startDocker(context.Background(), extraEnv, stdout, stderr, args...)
	if err != nil {
		return err
	}
	return wait()
}

// dockerOutput returns stdout only; dockerCombined interleaves stderr.
func dockerOutput(args ...string) ([]byte, error) {
	var b bytes.Buffer
	err := dockerRun(nil, &b, nil, args...)
	return b.Bytes(), err
}

func dockerCombined(extraEnv []string, args ...string) ([]byte, error) {
	var b bytes.Buffer
	err := dockerRun(extraEnv, &b, &b, args...)
	return b.Bytes(), err
}

// worldStatus reports the container state, refined for running worlds into
// "starting" until Bedrock has logged readiness — the container is up ~30s
// before anyone can actually join.
func worldStatus(name string) string { s, _ := worldStatusVersion(name); return s }

// versionRe matches the Bedrock server's startup announcement, e.g.
// "[... INFO] Version: 1.26.45.01".
var versionRe = regexp.MustCompile(`Version:? v?(\d+\.\d+\.\d+(?:\.\d+)?)`)

// worldStatusVersion also extracts the running Bedrock version from the same
// log read the "starting" refinement already does. Version is empty for
// stopped worlds — they run VERSION: LATEST, so whatever they logged last
// time may no longer be what the next start downloads.
func worldStatusVersion(name string) (status, version string) {
	out, err := dockerOutput("inspect", "-f",
		"{{.State.Status}}|{{.State.StartedAt}}", "mc-"+name)
	if err != nil {
		return "stopped", ""
	}
	st, startedAt, _ := strings.Cut(strings.TrimSpace(string(out)), "|")
	if st == "running" && startedAt != "" {
		logs, _ := dockerCombined(nil, "logs", "--since", startedAt, "mc-"+name)
		if m := versionRe.FindSubmatch(logs); m != nil {
			version = string(m[1])
		}
		if !bytes.Contains(logs, []byte("Server started")) {
			return "starting", version
		}
	}
	return st, version
}

// sidecarWarn reports why a world's tailscale sidecar can't carry traffic
// ("" = healthy). The game container can show "running" while its shared
// network namespace is dead — a sidecar that crash-loops or never logged in
// takes the world's tailnet *and* LAN presence down with it, so surfacing
// this next to the game status is what makes the panel honest. A var so
// tests can stub it without docker.
var sidecarWarn = func(name string) string {
	out, err := dockerOutput("inspect", "-f",
		"{{.State.Status}}|{{.RestartCount}}|{{.State.StartedAt}}", "ts-"+name)
	if err != nil {
		return "tailnet sidecar missing — press Restart"
	}
	parts := strings.Split(strings.TrimSpace(string(out)), "|")
	if parts[0] != "running" {
		return "tailnet sidecar not running — press Restart"
	}
	if len(parts) == 3 {
		if n, _ := strconv.Atoi(parts[1]); n > 3 {
			if t, err := time.Parse(time.RFC3339Nano, parts[2]); err == nil && time.Since(t) < 2*time.Minute {
				return "tailnet sidecar is crash-looping — is an auth key configured?"
			}
		}
	}
	st, err := dockerOutput("exec", "ts-"+name, "tailscale", "status", "--json", "--peers=false")
	if err != nil {
		return "tailnet sidecar not responding"
	}
	var s struct{ BackendState string }
	if json.Unmarshal(st, &s) == nil && (s.BackendState == "NeedsLogin" || s.BackendState == "NoState") {
		return "tailnet sidecar not signed in — world unreachable; press Restart"
	}
	return ""
}

type dockerStat struct {
	Name     string `json:"Name"`
	CPUPerc  string `json:"CPUPerc"`
	MemUsage string `json:"MemUsage"`
}

// dockerStats snapshots CPU/RAM for every running world in one call (rather
// than one docker-stats process per world), keyed by world name.
func dockerStats() map[string]dockerStat {
	out := map[string]dockerStat{}
	b, err := dockerOutput("stats", "--no-stream", "--format", "{{json .}}")
	if err != nil {
		return out
	}
	for _, line := range strings.Split(strings.TrimSpace(string(b)), "\n") {
		var s dockerStat
		if line == "" || json.Unmarshal([]byte(line), &s) != nil || !strings.HasPrefix(s.Name, "mc-") {
			continue
		}
		mem, _, _ := strings.Cut(s.MemUsage, " / ") // drop the "/ total" side — it's the host limit, not the world's
		s.MemUsage = mem
		out[strings.TrimPrefix(s.Name, "mc-")] = s
	}
	return out
}

// regen rewrites the generated compose file: per world, a tailscale/tailscale
// sidecar (the world's tailnet node, mc-<name>) plus the Bedrock server
// sharing its network namespace. If the manifest can't be read, the existing
// compose file is left alone.
func regen() error {
	ws, err := load()
	if err != nil {
		return err
	}
	var b strings.Builder
	b.WriteString("# GENERATED by homerealm — edit via the panel or CLI, not by hand.\nservices:\n")
	for _, w := range ws {
		env := [][2]string{
			{"EULA", "TRUE"}, {"VERSION", "LATEST"}, {"SERVER_NAME", w.Name},
			{"GAMEMODE", w.Mode}, {"DIFFICULTY", w.Difficulty},
			{"LEVEL_NAME", w.Name}, {"ALLOW_CHEATS", strconv.FormatBool(w.Cheats)},
			{"ALLOW_LIST", "false"}, {"MAX_PLAYERS", strconv.Itoa(w.MaxPlayers)},
			{"VIEW_DISTANCE", strconv.Itoa(w.ViewDistance)},
			{"DEFAULT_PLAYER_PERMISSION_LEVEL", w.DefaultPermission},
		}
		if w.Seed != "" {
			env = append(env, [2]string{"LEVEL_SEED", w.Seed})
		}
		if w.LevelType != "" && w.LevelType != "DEFAULT" {
			env = append(env, [2]string{"LEVEL_TYPE", w.LevelType})
		}
		var envs []string
		for _, kv := range env {
			// Escape $ as $$ so docker-compose won't interpolate a ${VAR} out
			// of any value (e.g. a world seed a user typed) when it reads this
			// generated file.
			val := strings.ReplaceAll(fmt.Sprint(kv[1]), "$", "$$")
			envs = append(envs, fmt.Sprintf("%s: %q", kv[0], val))
		}
		net := ""
		if discovery && w.IP != "" {
			net = fmt.Sprintf("\n    networks: { default: {}, %s: { ipv4_address: %q } }",
				macvlanNetwork, w.IP)
		}
		fmt.Fprintf(&b, `  ts-%[1]s:
    image: %[2]s
    container_name: ts-%[1]s
    hostname: mc-%[1]s
    restart: unless-stopped
    environment: { TS_AUTHKEY: "${TS_AUTHKEY}", TS_STATE_DIR: "/var/lib/tailscale", TS_USERSPACE: "false", TS_AUTH_ONCE: "true" }
    devices: ["/dev/net/tun"]
    cap_add: ["NET_ADMIN"]
    volumes: ["%[3]s/_tailscale/%[1]s:/var/lib/tailscale"]
    ports: ["%[4]d:19132/udp"]%[5]s
  mc-%[1]s:
    image: %[6]s
    container_name: mc-%[1]s
    restart: unless-stopped
    network_mode: "service:ts-%[1]s"
    depends_on: [ts-%[1]s]
    environment: { %[7]s }
    volumes: ["%[3]s/%[1]s:/data"]
`, w.Name, tailscaleImage, hostData, w.Port, net, bedrockImage, strings.Join(envs, ", "))
	}
	if discovery {
		fmt.Fprintf(&b, "networks:\n  %s: { external: true }\n", macvlanNetwork)
	}
	return os.WriteFile(composeFile, []byte(b.String()), 0o644)
}

func compose(args ...string) { composeEnv(nil, args...) }

func composeEnv(extraEnv []string, args ...string) {
	out, err := dockerCombined(extraEnv, append([]string{"compose", "-p", project, "-f", composeFile}, args...)...)
	if err != nil {
		s := string(out)
		if len(s) > 500 {
			s = s[len(s)-500:]
		}
		log.Printf("compose %v failed: %s", args, s)
	}
}

// composeUp brings one world's service pair up (explicitly named — a bare
// `up -d` would also start deliberately-stopped worlds). With an OAuth
// client configured it mints a fresh auth key for the sidecar; the key
// travels only through the compose subprocess's environment, never to
// disk. A changed key recreates the sidecar (compose sees env drift) —
// harmless for a logged-in sidecar (TS_AUTH_ONCE ignores the new key) and
// exactly the fix for one that never managed to log in.
func composeUp(name string) { composeUpArgs(name, false) }

func composeUpArgs(name string, force bool) {
	var env []string
	if key, err := mintAuthKey(name); err != nil {
		log.Printf("mint auth key for %s: %v (falling back to TS_AUTHKEY)", name, err)
	} else if key != "" {
		env = []string{"TS_AUTHKEY=" + key}
	}
	args := []string{"up", "-d"}
	if force {
		args = append(args, "--force-recreate")
	}
	composeEnv(env, append(args, "ts-"+name, "mc-"+name)...)
}

func docker(args ...string) {
	if err := dockerRun(nil, nil, nil, args...); err != nil {
		log.Printf("docker %v: %v", args, err)
	}
}

// ---------- bedrock version updates ----------

var bedrockLinksURL = getenv("BEDROCK_LINKS_URL",
	"https://net-secondary.web.minecraft-services.net/api/v1.0/download/links")

var (
	bedrockLatestMu  sync.Mutex
	bedrockLatestVal string
	bedrockLatestAt  time.Time
)

var bedrockZipRe = regexp.MustCompile(`bedrock-server-(\d+(?:\.\d+)+)\.zip`)

// latestBedrock returns the newest Bedrock server version Mojang publishes —
// the same API the server image's downloader consults — cached for an hour
// (failures too, so an offline NAS doesn't retry every page load). "" means
// "no update hint available", never an error the UI has to handle.
func latestBedrock() string {
	bedrockLatestMu.Lock()
	defer bedrockLatestMu.Unlock()
	if time.Since(bedrockLatestAt) < time.Hour {
		return bedrockLatestVal
	}
	bedrockLatestAt, bedrockLatestVal = time.Now(), ""
	resp, err := httpClient.Get(bedrockLinksURL)
	if err != nil {
		log.Printf("bedrock version check: %v", err)
		return ""
	}
	defer resp.Body.Close()
	var body struct {
		Result struct {
			Links []struct {
				DownloadType string `json:"downloadType"`
				DownloadURL  string `json:"downloadUrl"`
			} `json:"links"`
		} `json:"result"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&body); err != nil {
		log.Printf("bedrock version check: %v", err)
		return ""
	}
	for _, l := range body.Result.Links {
		if l.DownloadType == "serverBedrockLinux" {
			if m := bedrockZipRe.FindStringSubmatch(l.DownloadURL); m != nil {
				bedrockLatestVal = m[1]
			}
		}
	}
	return bedrockLatestVal
}

// verEqual compares versions component-wise over the shorter length with
// leading zeros stripped, because the same release appears as e.g.
// "1.26.44.3" in server logs and "1.26.44.03" in download URLs. Erring
// toward "equal" avoids nagging about updates that aren't real.
func verEqual(a, b string) bool {
	pa, pb := strings.Split(a, "."), strings.Split(b, ".")
	n := min(len(pa), len(pb))
	for i := 0; i < n; i++ {
		if strings.TrimLeft(pa[i], "0") != strings.TrimLeft(pb[i], "0") {
			return false
		}
	}
	return true
}

// updateAvailable returns the newer version a running world could restart
// into, or "" when it's current (or nothing is known either way).
func updateAvailable(running string) string {
	latest := latestBedrock()
	if running == "" || latest == "" || verEqual(running, latest) {
		return ""
	}
	return latest
}

// ---------- tailnet auth keys ----------

func canMint() bool { return tsOAuthID != "" && tsOAuthSecret != "" }

var httpClient = &http.Client{Timeout: 15 * time.Second}

// mintAuthKey creates a single-use, pre-authorized, tagged tailnet auth key
// via the Tailscale API, so world sidecars join the tailnet without anyone
// handling keys by hand. Returns "" (no error) when no OAuth client is
// configured — callers fall back to the static TS_AUTHKEY.
func mintAuthKey(world string) (string, error) {
	if !canMint() {
		return "", nil
	}
	tok, err := oauthToken()
	if err != nil {
		return "", err
	}
	payload, _ := json.Marshal(map[string]any{
		"capabilities": map[string]any{"devices": map[string]any{"create": map[string]any{
			"reusable": false, "ephemeral": false, "preauthorized": true,
			"tags": []string{tsTag},
		}}},
		"expirySeconds": 600, // only needs to outlive container startup; node identity persists
		"description":   "homerealm world " + world,
	})
	req, err := http.NewRequest("POST", tsAPIBase+"/api/v2/tailnet/-/keys", bytes.NewReader(payload))
	if err != nil {
		return "", err
	}
	req.Header.Set("Authorization", "Bearer "+tok)
	req.Header.Set("Content-Type", "application/json")
	resp, err := httpClient.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		b, _ := io.ReadAll(io.LimitReader(resp.Body, 500))
		return "", fmt.Errorf("keys API: %s: %s", resp.Status, b)
	}
	var out struct{ Key string }
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil || out.Key == "" {
		return "", fmt.Errorf("keys API: no key in response (%v)", err)
	}
	return out.Key, nil
}

func oauthToken() (string, error) {
	form := url.Values{"client_id": {tsOAuthID}, "client_secret": {tsOAuthSecret}}
	resp, err := httpClient.PostForm(tsAPIBase+"/api/v2/oauth/token", form)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		b, _ := io.ReadAll(io.LimitReader(resp.Body, 500))
		return "", fmt.Errorf("oauth token: %s: %s", resp.Status, b)
	}
	var out struct {
		AccessToken string `json:"access_token"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil || out.AccessToken == "" {
		return "", fmt.Errorf("oauth token: bad response (%v)", err)
	}
	return out.AccessToken, nil
}

// alloc picks the next free LAN port and (if discovery) LAN IP.
func alloc(ws []world) (port int, ip string, ok bool) {
	port = basePort - 1
	for _, w := range ws {
		if w.Port > port {
			port = w.Port
		}
	}
	port++
	if discovery {
		octet := worldIPFirst - 1
		for _, w := range ws {
			if w.IP == "" {
				continue
			}
			if i := strings.LastIndex(w.IP, "."); i >= 0 {
				if n, err := strconv.Atoi(w.IP[i+1:]); err == nil && n > octet {
					octet = n
				}
			}
		}
		octet++
		if octet > worldIPLast {
			return 0, "", false
		}
		ip = worldIPPrefix + strconv.Itoa(octet)
	}
	return port, ip, true
}

func own(path string) {
	exec.Command("chown", "-R", puid+":"+pgid, path).Run()
	exec.Command("chmod", "-R", "u+rwX,g+rwX", path).Run()
}

// The name stops at a line break so a cut-off log line can't swallow the next
// player's.
var playerRe = regexp.MustCompile(`Player connected: ([^,\r\n]+), xuid: (\d+)`)

// parsePlayers extracts xuid -> gamertag from container logs; the latest
// connection wins, so a renamed player shows their current name.
func parsePlayers(logs string) map[string]string {
	players := map[string]string{}
	for _, m := range playerRe.FindAllStringSubmatch(logs, -1) {
		players[m[2]] = strings.TrimSpace(m[1])
	}
	return players
}

// seenPlayers merges players from container logs into a persistent per-world roster.
func seenPlayers(name string) map[string]string {
	rosterFile := filepath.Join(dataDir, name, "players_seen.json")
	roster := map[string]string{}
	if b, err := os.ReadFile(rosterFile); err == nil {
		json.Unmarshal(b, &roster)
	}
	logs, _ := dockerOutput("logs", "mc-"+name)
	maps.Copy(roster, parsePlayers(string(logs)))
	if b, err := json.Marshal(roster); err == nil {
		os.WriteFile(rosterFile, b, 0o644)
	}
	return roster
}

// writeFileAtomic replaces path via a temp file + rename, so a crash or full
// disk leaves the old file intact. An existing file keeps its mode and owner,
// because game containers read some of these files as PUID:PGID; a new one is
// 0644.
func writeFileAtomic(path string, b []byte) error {
	f, err := os.CreateTemp(filepath.Dir(path), "."+filepath.Base(path)+".tmp-*")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name()) // no-op once renamed
	if err := fillTemp(f, path, b); err != nil {
		f.Close()
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	return os.Rename(f.Name(), path)
}

// fillTemp writes b to f and gives it the owner and mode of the file at path.
func fillTemp(f *os.File, path string, b []byte) error {
	mode := fs.FileMode(0o644) // CreateTemp makes it 0600
	fi, err := os.Stat(path)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	if err == nil {
		mode = fi.Mode().Perm()
		if st, ok := fi.Sys().(*syscall.Stat_t); ok {
			if err := f.Chown(int(st.Uid), int(st.Gid)); err != nil {
				return err
			}
		}
	}
	if err := f.Chmod(mode); err != nil {
		return err
	}
	if _, err := f.Write(b); err != nil {
		return err
	}
	return f.Sync()
}

// permissions reads a world's non-default permission levels by xuid. Only a
// missing file means "everyone is a member"; any other failure is an error,
// because setPermission would otherwise overwrite every player's level.
func permissions(name string) (map[string]string, error) {
	path := filepath.Join(dataDir, name, "permissions.json")
	out := map[string]string{}
	b, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return out, nil
	}
	if err != nil {
		return nil, err
	}
	var entries []struct{ Permission, Xuid string }
	if err := json.Unmarshal(b, &entries); err != nil {
		return nil, fmt.Errorf("parse %s: %w", path, err)
	}
	for _, e := range entries {
		out[e.Xuid] = e.Permission
	}
	return out, nil
}

func setPermission(name, xuid, level string) error {
	ps, err := permissions(name)
	if err != nil {
		return err
	}
	if level == "member" {
		delete(ps, xuid)
	} else {
		ps[xuid] = level
	}
	type entry struct {
		Permission string `json:"permission"`
		Xuid       string `json:"xuid"`
	}
	entries := []entry{}
	for k, v := range ps {
		entries = append(entries, entry{v, k})
	}
	sort.Slice(entries, func(i, j int) bool { return entries[i].Xuid < entries[j].Xuid })
	b, err := json.MarshalIndent(entries, "", " ")
	if err != nil {
		return err
	}
	return writeFileAtomic(filepath.Join(dataDir, name, "permissions.json"), b)
}

// ---------- HTML ----------

//go:embed base.tmpl list.tmpl world.tmpl
var tmplFS embed.FS

var tmplFuncs = template.FuncMap{
	"opts": func(values []string, current string) template.HTML {
		var b strings.Builder
		for _, v := range values {
			sel := ""
			if v == current {
				sel = " selected"
			}
			fmt.Fprintf(&b, "<option%s>%s</option>", sel, template.HTMLEscapeString(v))
		}
		return template.HTML(b.String())
	},
	"initial": func(s string) string {
		for _, r := range s {
			return strings.ToUpper(string(r))
		}
		return "?"
	},
}

var (
	listPage  = template.Must(template.New("base.tmpl").Funcs(tmplFuncs).ParseFS(tmplFS, "base.tmpl", "list.tmpl"))
	worldPage = template.Must(template.New("base.tmpl").Funcs(tmplFuncs).ParseFS(tmplFS, "base.tmpl", "world.tmpl"))
)

type playerView struct{ Xuid, Tag, Level string }

type worldView struct {
	world
	Status             string
	CheatsStr          string
	Tailnet            string
	ModeIcon, DiffIcon string
	Strip              template.CSS // per-world terrain banner gradient
	HomeAuto           bool         // discovery: appears under LAN Games
	Players            []playerView
	PermsUnreadable    bool // permissions.json is damaged: levels are unknown
	CanManage          bool
	CPU, Mem           string // live docker-stats snapshot; empty when not running
	TailscaleIP        string // the world's own tailnet IP; empty until it's joined
	TailscaleDNS       string // full MagicDNS name (mc-<name>.<tailnet>.ts.net); empty until joined
	Warn               string // component health: why the world is less alive than Status claims
	MCVersion          string // Bedrock version from the running server's startup log
	UpdateTo           string // newer Bedrock version available; empty when current/unknown
	Identified         bool   // viewer is a signed-in tailnet user (not an anonymous LAN/reader)
}

type section struct {
	Title  string
	Worlds []worldView
}

type pageView struct {
	Sections               []section
	HasWorlds              bool
	Presets                []preset
	DiscoveryNote, Version string
	Build                  template.HTML
	Identity, Role         string
	CanCreate, IsReader    bool
	LoadError              string // set when worlds.json is unreadable: shown instead of the list
	ShowFilter             bool   // enough worlds that a name filter earns its place
}

// worldPageView backs the per-world detail page (/world/<name>).
type worldPageView struct {
	worldView
	Modes, Diffs, Perms, Bools []string
	Version                    string
	Build                      template.HTML
	Identity, Role             string
	Back                       string
	Backups                    []backupView
}

func buildWorldView(wd world, login string, rl role, stat dockerStat, peer tsPeer) worldView {
	status, mcVersion := worldStatusVersion(wd.Name)
	identified := rl >= roleUser
	// Operational detail (CPU/RAM, sidecar health) is shown to signed-in
	// tailnet users only — anonymous LAN/reader viewers don't get it, and
	// neither does the JSON API for them (see apiWorlds).
	warn, cpu, mem := "", "", ""
	if identified {
		cpu, mem = stat.CPUPerc, stat.MemUsage
		if status == "running" || status == "starting" {
			warn = sidecarWarn(wd.Name) // only a "running" game can lie about reachability
		}
	}
	return worldView{
		world: wd, Status: status,
		CheatsStr: strconv.FormatBool(wd.Cheats),
		Tailnet:   "mc-" + wd.Name,
		ModeIcon:  modeIcon(wd.Mode), DiffIcon: diffIcon(wd.Difficulty),
		Strip:      terrain(wd.Name),
		HomeAuto:   discovery && wd.IP != "",
		CanManage:  canManage(login, rl, &wd),
		Identified: identified,
		CPU:        cpu, Mem: mem,
		TailscaleIP: peer.IP, TailscaleDNS: peer.DNS, Warn: warn,
		MCVersion: mcVersion, UpdateTo: updateAvailable(mcVersion)}
}

// tailscaleIPs snapshots each tailnet peer's IP in one Status() call, keyed
// by hostname (lowercased — that's how each world's ts-<name> sidecar
// registers, matching the "mc-<name>" hostname set in the generated
// compose file). Peers not yet joined (e.g. a world that was just created)
// simply won't have an entry, which callers treat as "IP not known yet".
type tsPeer struct{ IP, DNS string }

func tailscalePeers(ctx context.Context) map[string]tsPeer {
	out := map[string]tsPeer{}
	if localClient == nil {
		return out
	}
	st, err := localClient.Status(ctx)
	if err != nil {
		return out
	}
	for _, p := range st.Peer {
		if len(p.TailscaleIPs) > 0 {
			out[strings.ToLower(p.HostName)] = tsPeer{
				IP:  p.TailscaleIPs[0].String(),
				DNS: strings.TrimSuffix(p.DNSName, "."),
			}
		}
	}
	return out
}

// terrain renders a deterministic strip of "blocks" from the world's name, so
// every card gets a recognizable banner without any image assets.
func terrain(name string) template.CSS {
	pal := []string{"#4c9a2e", "#57b13a", "#3a7a21", "#8a5a32", "#75492a",
		"#8e8e85", "#a5a59b", "#d9c98e", "#5aa9d6"}
	h := fnv.New32a()
	h.Write([]byte(name))
	r := h.Sum32()
	const n = 14
	stops := make([]string, 0, n)
	for i := 0; i < n; i++ {
		r = r*1664525 + 1013904223 // LCG walk from the name's hash
		c := pal[r%uint32(len(pal))]
		stops = append(stops, fmt.Sprintf("%s %.2f%% %.2f%%", c,
			float64(i)*100/n, float64(i+1)*100/n))
	}
	return template.CSS("linear-gradient(90deg," + strings.Join(stops, ",") + ")")
}

var localClient *local.Client // set once tsnet is up; nil until then

// ---------- auth ----------
// Three tiers, resolved per request from Tailscale identity (WhoIs):
//
//	admin  — logins in PANEL_ADMINS (or any tailnet user if PANEL_ADMINS is
//	         empty): can do anything
//	user   — any other tailnet user: create worlds, manage/delete their own,
//	         read the rest
//	reader — everyone else (LAN listener, tagged nodes, unknown): read only
type role int

const (
	roleReader role = iota
	roleUser
	roleAdmin
)

func (r role) String() string {
	switch r {
	case roleAdmin:
		return "admin"
	case roleUser:
		return "user"
	}
	return "read-only"
}

var admins = parseAdmins(os.Getenv("PANEL_ADMINS"))

func parseAdmins(s string) []string {
	var out []string
	for _, a := range strings.Split(s, ",") {
		if a = strings.ToLower(strings.TrimSpace(a)); a != "" {
			out = append(out, a)
		}
	}
	return out
}

// requester resolves who is asking and what they may do. A var so tests can
// stub identities without a live tailnet.
var requester = func(r *http.Request) (login string, rl role) {
	if localClient == nil {
		return "", roleReader
	}
	ctx, cancel := context.WithTimeout(r.Context(), 2*time.Second)
	defer cancel()
	who, err := localClient.WhoIs(ctx, r.RemoteAddr)
	if err != nil || who.UserProfile == nil ||
		(who.Node != nil && len(who.Node.Tags) > 0) {
		return "", roleReader // LAN visitor, tagged node, or lookup failed
	}
	login = who.UserProfile.LoginName
	if len(admins) == 0 || contains(admins, strings.ToLower(login)) {
		return login, roleAdmin
	}
	return login, roleUser
}

// canManage: admins manage everything; users manage the worlds they own.
// Ownerless worlds (created before ownership existed) are admin-only.
func canManage(login string, rl role, w *world) bool {
	return rl == roleAdmin ||
		(rl == roleUser && w.Owner != "" && strings.EqualFold(w.Owner, login))
}

// authWorld loads the manifest and guards a mutating route on one world: 500
// if the manifest can't be read, 404 if the world doesn't exist, 403 if the
// requester may not manage it. Returns the full list and the world's entry in
// it; the entry is nil on failure (response already written).
func authWorld(w http.ResponseWriter, r *http.Request, name string) ([]world, *world) {
	ws, err := load()
	if err != nil {
		stateError(w, loadFailed, err)
		return nil, nil
	}
	wd := findWorld(ws, name)
	if wd == nil {
		http.Error(w, "no such world", 404)
		return nil, nil
	}
	if login, rl := requester(r); !canManage(login, rl, wd) {
		http.Error(w, "forbidden — not your world (owner: "+orDash(wd.Owner)+")", 403)
		return nil, nil
	}
	return ws, wd
}

func orDash(s string) string {
	if s == "" {
		return "unowned"
	}
	return s
}

// playersOf lists everyone who has joined, with their level. If the levels
// can't be read, it returns the players with an empty Level and the error.
func playersOf(name string) ([]playerView, error) {
	roster := seenPlayers(name)
	ps, err := permissions(name)
	var out []playerView
	for xuid, tag := range roster {
		level := ps[xuid]
		if level == "" && err == nil {
			level = "member"
		}
		out = append(out, playerView{Xuid: xuid, Tag: tag, Level: level})
	}
	sort.Slice(out, func(i, j int) bool {
		return strings.ToLower(out[i].Tag) < strings.ToLower(out[j].Tag)
	})
	return out, err
}

// sortWorlds orders live worlds above stopped ones (what a big list is
// scanned for), alphabetical within each group; stable so equal worlds keep
// their creation order.
func sortWorlds(ws []worldView) {
	weight := func(s string) int {
		if s == "running" || s == "starting" {
			return 0
		}
		return 1
	}
	sort.SliceStable(ws, func(i, j int) bool {
		if wi, wj := weight(ws[i].Status), weight(ws[j].Status); wi != wj {
			return wi < wj
		}
		return ws[i].Name < ws[j].Name
	})
}

func index(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path != "/" {
		http.NotFound(w, r)
		return
	}
	login, rl := requester(r)
	view := pageView{Presets: presets, Version: appVersion, Build: buildLabel(),
		Identity: login, Role: rl.String(),
		CanCreate: rl >= roleUser, IsReader: rl == roleReader}
	ws, err := load()
	if err != nil {
		log.Printf("%s: %v", loadFailed, err)
		view.LoadError, view.CanCreate = loadFailed, false
	}
	stats := dockerStats()
	peers := tailscalePeers(r.Context())
	var mine, others []worldView
	for _, wd := range ws {
		wv := buildWorldView(wd, login, rl, stats[wd.Name], peers["mc-"+wd.Name])
		if login != "" && strings.EqualFold(wd.Owner, login) {
			mine = append(mine, wv)
		} else {
			others = append(others, wv)
		}
	}
	sortWorlds(mine)
	sortWorlds(others)
	view.HasWorlds = len(mine)+len(others) > 0
	view.ShowFilter = len(mine)+len(others) >= 7
	if len(mine) > 0 && len(others) > 0 {
		view.Sections = []section{{"Your worlds", mine}, {"Everyone else’s", others}}
	} else if view.HasWorlds {
		view.Sections = []section{{"", append(mine, others...)}}
	}
	if discovery {
		view.DiscoveryNote = "Running worlds appear automatically under Friends → LAN Games on devices in the same network."
	} else {
		view.DiscoveryNote = "On Tailscale devices, add worlds via Servers → Add Server with address mc-<name>, port 19132."
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	if view.LoadError != "" {
		w.WriteHeader(500)
	}
	if err := listPage.ExecuteTemplate(w, "base.tmpl", view); err != nil {
		log.Printf("render: %v", err)
	}
}

// worldDetail renders the per-world management page. Reads are open to
// everyone who can reach the panel; the template hides controls the
// requester can't use and every action stays server-enforced.
func worldDetail(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("name")
	ws, err := load()
	if err != nil {
		stateError(w, loadFailed, err)
		return
	}
	wd := findWorld(ws, name)
	if wd == nil {
		http.NotFound(w, r)
		return
	}
	login, rl := requester(r)
	wv := buildWorldView(*wd, login, rl, dockerStats()[name], tailscalePeers(r.Context())["mc-"+name])
	players, err := playersOf(name)
	if err != nil {
		log.Printf("permissions on %s: %v", name, err)
	}
	wv.Players, wv.PermsUnreadable = players, err != nil
	view := worldPageView{worldView: wv,
		Modes: modes, Diffs: diffs, Perms: perms, Bools: []string{"false", "true"},
		Version: appVersion, Build: buildLabel(), Identity: login, Role: rl.String(),
		Back: "/world/" + name, Backups: listBackups(name)}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	if err := worldPage.ExecuteTemplate(w, "base.tmpl", view); err != nil {
		log.Printf("render: %v", err)
	}
}

// ---------- JSON API (used by the CLI) ----------
//
// This endpoint is unauthenticated and served on the plain-HTTP LAN listener
// as well as the tailnet, so it deliberately projects an explicit, minimal
// set of fields rather than embedding the whole world struct. Low-sensitivity
// fields the CLI list and the status poll need (name/status/port/mode/…) go to
// everyone; owner identity and live operational detail (CPU/RAM, sidecar
// health) are added only for signed-in tailnet users. The world seed is never
// exposed here at all.
func apiWorlds(w http.ResponseWriter, r *http.Request) {
	type wireWorld struct {
		Name       string `json:"name"`
		Status     string `json:"status"`
		Tailnet    string `json:"tailnet"`
		Port       int    `json:"port"`
		Mode       string `json:"mode"`
		Difficulty string `json:"difficulty"`
		MCVersion  string `json:"mc_version,omitempty"`
		UpdateTo   string `json:"update_to,omitempty"`
		// Signed-in tailnet users only:
		Owner string `json:"owner,omitempty"`
		CPU   string `json:"cpu,omitempty"`
		Mem   string `json:"mem,omitempty"`
		Warn  string `json:"warn,omitempty"`
	}
	w.Header().Set("Content-Type", "application/json")
	ws, err := load()
	if err != nil {
		log.Printf("%s: %v", loadFailed, err)
		w.WriteHeader(500)
		json.NewEncoder(w).Encode(map[string]string{"error": loadFailed})
		return
	}
	_, rl := requester(r)
	identified := rl >= roleUser
	var stats map[string]dockerStat
	if identified {
		stats = dockerStats() // skip the docker-stats call for anonymous pollers
	}
	out := []wireWorld{}
	for _, wd := range ws {
		st, mcv := worldStatusVersion(wd.Name)
		ww := wireWorld{
			Name: wd.Name, Status: st, Tailnet: "mc-" + wd.Name,
			Port: wd.Port, Mode: wd.Mode, Difficulty: wd.Difficulty,
			MCVersion: mcv, UpdateTo: updateAvailable(mcv),
		}
		if identified {
			s := stats[wd.Name]
			ww.Owner, ww.CPU, ww.Mem = wd.Owner, s.CPUPerc, s.MemUsage
			if st == "running" || st == "starting" {
				ww.Warn = sidecarWarn(wd.Name)
			}
		}
		out = append(out, ww)
	}
	json.NewEncoder(w).Encode(out)
}

func apiVersion(w http.ResponseWriter, _ *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]string{"version": appVersion})
}

// ---------- actions ----------
func findWorld(ws []world, name string) *world {
	for i := range ws {
		if ws[i].Name == name {
			return &ws[i]
		}
	}
	return nil
}

var backRe = regexp.MustCompile(`^/world/[a-z0-9-]{1,20}$`)

// back redirects with 302 (the CLI greps for it) — to the detail page the
// form came from when it names one (validated, so it can't be an open
// redirect), otherwise to the list.
func back(w http.ResponseWriter, r *http.Request) {
	to := r.FormValue("back")
	if !backRe.MatchString(to) {
		to = "/"
	}
	http.Redirect(w, r, to, http.StatusFound)
}

func newWorld(w http.ResponseWriter, r *http.Request) {
	login, rl := requester(r)
	if rl < roleUser {
		http.Error(w, "forbidden — sign in via Tailscale to create worlds", 403)
		return
	}
	mu.Lock()
	defer mu.Unlock()
	ws, err := load()
	if err != nil {
		stateError(w, loadFailed, err)
		return
	}
	name := strings.ToLower(strings.TrimSpace(r.FormValue("name")))
	var pre *preset
	for i := range presets {
		if presets[i].Key == r.FormValue("preset") {
			pre = &presets[i]
		}
	}
	mode := r.FormValue("mode")
	if pre != nil {
		mode = pre.Mode
	} else if mode == "" {
		mode = "survival"
	}
	if !nameRe.MatchString(name) || !contains(modes, mode) {
		http.Error(w, "bad name/mode", 400)
		return
	}
	if findWorld(ws, name) != nil {
		http.Error(w, "world exists", 409)
		return
	}
	port, ip, ok := alloc(ws)
	if !ok {
		http.Error(w, "no free world IPs — raise WORLD_IP_LAST", 507)
		return
	}
	wd := defaultWorld(name, port, ip, mode)
	wd.Owner = login
	wd.Seed = strings.TrimSpace(r.FormValue("seed"))
	if r.FormValue("flat") != "" {
		wd.LevelType = "FLAT"
	}
	setToggles(&wd, r)
	if pre != nil {
		wd.Difficulty, wd.Cheats = pre.Difficulty, pre.Cheats
	} else if mode == "creative" {
		wd.Difficulty, wd.Cheats = "peaceful", true
	}
	if err := save(append(ws, wd)); err != nil {
		stateError(w, saveFailed, err)
		return
	}
	d := filepath.Join(dataDir, name)
	os.MkdirAll(d, 0o775)
	own(d)
	os.MkdirAll(filepath.Join(tsStateRoot, name), 0o700)
	if err := regen(); err != nil {
		stateError(w, regenFailed, err)
		return
	}
	composeUp(name)
	applyGamerules(name)
	back(w, r)
}

// setToggles reads the family-toggle checkboxes (absent = unchecked = the
// vanilla behavior; both forms that post here always include them).
func setToggles(wd *world, r *http.Request) {
	wd.OneSleep = r.FormValue("one_sleep") != ""
	wd.KeepInv = r.FormValue("keep_inventory") != ""
	wd.NoMobGrief = r.FormValue("no_mob_grief") != ""
	wd.ShowCoords = r.FormValue("show_coordinates") != ""
}

func settings(w http.ResponseWriter, r *http.Request) {
	mu.Lock()
	defer mu.Unlock()
	name := r.PathValue("name")
	ws, wd := authWorld(w, r, name)
	if wd == nil {
		return
	}
	mode := formOr(r, "mode", wd.Mode)
	diff := formOr(r, "difficulty", wd.Difficulty)
	perm := formOr(r, "default_permission", wd.DefaultPermission)
	if !contains(modes, mode) || !contains(diffs, diff) || !contains(perms, perm) {
		http.Error(w, "bad value", 400)
		return
	}
	wd.Mode, wd.Difficulty, wd.DefaultPermission = mode, diff, perm
	wd.Cheats = r.FormValue("cheats") == "true"
	wd.MaxPlayers = clamp(formInt(r, "max_players", 10), 1, 30)
	wd.ViewDistance = clamp(formInt(r, "view_distance", 10), 5, 32)
	setToggles(wd, r)
	if err := save(ws); err != nil {
		stateError(w, saveFailed, err)
		return
	}
	if err := regen(); err != nil {
		stateError(w, regenFailed, err)
		return
	}
	composeUp(name)
	applyGamerules(name)
	back(w, r)
}

func permission(w http.ResponseWriter, r *http.Request) {
	mu.Lock()
	defer mu.Unlock()
	name := r.PathValue("name")
	if _, wd := authWorld(w, r, name); wd == nil {
		return
	}
	xuid, level := r.FormValue("xuid"), r.FormValue("level")
	if !xuidRe.MatchString(xuid) || !contains(perms, level) {
		http.Error(w, "bad value", 400)
		return
	}
	if err := setPermission(name, xuid, level); err != nil {
		// The cause goes only to the log: it contains host paths.
		log.Printf("set permission on %s: %v", name, err)
		http.Error(w, "permissions.json couldn't be read or saved, so no permission was changed — details in the panel log", 500)
		return
	}
	docker("restart", "mc-"+name)
	back(w, r)
}

func clone(w http.ResponseWriter, r *http.Request) {
	login, rl := requester(r)
	mu.Lock()
	defer mu.Unlock()
	ws, err := load()
	if err != nil {
		stateError(w, loadFailed, err)
		return
	}
	name := r.PathValue("name")
	src := findWorld(ws, name)
	if src == nil {
		http.Error(w, "no such world", 404)
		return
	}
	// Cloning cold-stops the source for the copy, so it takes manage rights.
	if !canManage(login, rl, src) {
		http.Error(w, "forbidden — not your world (owner: "+orDash(src.Owner)+")", 403)
		return
	}
	newname := strings.ToLower(strings.TrimSpace(r.FormValue("newname")))
	if !nameRe.MatchString(newname) {
		http.Error(w, "bad name", 400)
		return
	}
	if findWorld(ws, newname) != nil {
		http.Error(w, "world exists", 409)
		return
	}
	port, ip, ok := alloc(ws)
	if !ok {
		http.Error(w, "no free world IPs — raise WORLD_IP_LAST", 507)
		return
	}
	dst := filepath.Join(dataDir, newname)
	_, statErr := os.Stat(dst)
	wasRunning := worldStatus(name) == "running"
	if wasRunning { // cold copy: leveldb hates live copies
		docker("stop", "mc-"+name)
	}
	if err := os.CopyFS(dst, os.DirFS(filepath.Join(dataDir, name))); err != nil {
		log.Printf("clone copy: %v", err)
	}
	oldWorld := filepath.Join(dst, "worlds", name)
	if _, err := os.Stat(oldWorld); err == nil {
		os.Rename(oldWorld, filepath.Join(dst, "worlds", newname))
	}
	own(dst)
	if wasRunning {
		docker("start", "mc-"+name)
	}
	wd := *src
	wd.Name, wd.Port, wd.IP = newname, port, ip
	wd.Owner = login
	if err := save(append(ws, wd)); err != nil {
		if errors.Is(statErr, fs.ErrNotExist) { // drop our copy only, never a directory that was already there
			os.RemoveAll(dst)
		}
		stateError(w, saveFailed, err)
		return
	}
	os.MkdirAll(filepath.Join(tsStateRoot, newname), 0o700) // fresh tailnet identity
	if err := regen(); err != nil {
		stateError(w, regenFailed, err)
		return
	}
	composeUp(newname)
	applyGamerules(newname)
	back(w, r)
}

func deleteWorld(w http.ResponseWriter, r *http.Request) {
	mu.Lock()
	defer mu.Unlock()
	name := r.PathValue("name")
	ws, wd := authWorld(w, r, name)
	if wd == nil {
		return
	}
	keep := []world{}
	for _, wd := range ws {
		if wd.Name != name {
			keep = append(keep, wd)
		}
	}
	// Save first: if it fails, the world is still listed and must still have
	// its containers and data.
	if err := save(keep); err != nil {
		stateError(w, saveFailed, err)
		return
	}
	compose("rm", "-sf", "mc-"+name, "ts-"+name)
	arch := filepath.Join(dataDir, "_archive")
	os.MkdirAll(arch, 0o775)
	stamp := time.Now().Format("20060102-1504")
	if err := os.Rename(filepath.Join(dataDir, name), filepath.Join(arch, name+"-"+stamp)); err != nil {
		log.Printf("archive %s: %v", name, err)
	}
	// Drop the world's tailnet identity; the node goes offline and can be
	// removed from the admin console (a restored world re-auths as new).
	os.RemoveAll(filepath.Join(tsStateRoot, name))
	if err := regen(); err != nil {
		stateError(w, regenFailed, err)
		return
	}
	back(w, r)
}

// ensureSidecar migrates a world created before the Tailscale sidecar model:
// Start/Restart otherwise call docker start/restart directly on ts-<name>,
// which never existed for worlds whose compose entry (and sidecar state
// dir) was never generated. New/Settings/Clone already do this themselves;
// this covers the same first-touch case for Start/Restart.
func ensureSidecar(name string) error {
	stateDir := filepath.Join(tsStateRoot, name)
	if _, err := os.Stat(stateDir); os.IsNotExist(err) {
		os.MkdirAll(stateDir, 0o700)
		own(stateDir)
	}
	if err := dockerRun(nil, nil, nil, "inspect", "ts-"+name); err != nil {
		if err := regen(); err != nil {
			return err
		}
		composeUp(name)
		return nil
	}
	// Self-heal: a sidecar that exists but can't carry traffic (never signed
	// in, crash-looping) is recreated — with a freshly minted key when an
	// OAuth client is configured, which is what a stuck login needs. Only
	// attempted when some key source exists; recreating with no key at all
	// would just crash-loop again.
	if sidecarWarn(name) != "" && (canMint() || tsAuthKey != "") {
		if err := regen(); err != nil {
			return err
		}
		composeUp(name)
	}
	return nil
}

func start(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("name")
	if _, wd := authWorld(w, r, name); wd == nil {
		return
	}
	if err := ensureSidecar(name); err != nil {
		stateError(w, regenFailed, err)
		return
	}
	docker("start", "ts-"+name, "mc-"+name)
	applyGamerules(name)
	back(w, r)
}

func stop(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("name")
	if _, wd := authWorld(w, r, name); wd == nil {
		return
	}
	docker("stop", "mc-"+name) // sidecar stays up; node stays reachable
	back(w, r)
}

func restart(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("name")
	if _, wd := authWorld(w, r, name); wd == nil {
		return
	}
	if err := ensureSidecar(name); err != nil {
		stateError(w, regenFailed, err)
		return
	}
	docker("restart", "mc-"+name)
	applyGamerules(name)
	back(w, r)
}

// updateWorld pulls the latest server image and force-recreates the world's
// pair — the productized form of "recreate on a fresh image": the recreate
// picks up both a newer wrapper image and (via VERSION: LATEST) the newest
// Bedrock, where a plain restart only gets the latter.
func updateWorld(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("name")
	if _, wd := authWorld(w, r, name); wd == nil {
		return
	}
	docker("pull", bedrockImage)
	if err := regen(); err != nil {
		stateError(w, regenFailed, err)
		return
	}
	composeUpArgs(name, true)
	applyGamerules(name)
	back(w, r)
}

// ---------- console ----------

// consoleStream tails the world's container log as Server-Sent Events until
// the client disconnects (which cancels r.Context(), killing the `docker
// logs -f` subprocess via CommandContext).
func consoleStream(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("name")
	if _, wd := authWorld(w, r, name); wd == nil {
		return
	}
	flusher, ok := w.(http.Flusher)
	if !ok {
		http.Error(w, "streaming unsupported", 500)
		return
	}
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")

	pr, pw := io.Pipe()
	wait, err := startDocker(r.Context(), nil, pw, pw, "logs", "-f", "--tail", "200", "mc-"+name)
	if err != nil {
		http.Error(w, "world not running", 502)
		return
	}
	go func() { wait(); pw.Close() }()

	w.WriteHeader(200)
	flusher.Flush()
	sc := bufio.NewScanner(pr)
	sc.Buffer(make([]byte, 64*1024), 1024*1024)
	for sc.Scan() {
		fmt.Fprintf(w, "data: %s\n\n", strings.TrimRight(sc.Text(), "\r"))
		flusher.Flush()
	}
}

// sendCommand runs one console command via the itzg image's bundled
// send-command script (docker exec, not a shell — no injection risk from
// the split args). A var so tests can stub it without a live container.
var sendCommand = func(name string, args []string) error {
	return dockerRun(nil, nil, nil, append([]string{"exec", "mc-" + name, "send-command"}, args...)...)
}

func command(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("name")
	if _, wd := authWorld(w, r, name); wd == nil {
		return
	}
	fields := strings.Fields(r.FormValue("cmd"))
	if len(fields) == 0 || len(fields) > 50 {
		http.Error(w, "bad command", 400)
		return
	}
	if err := sendCommand(name, fields); err != nil {
		http.Error(w, "command failed — is the world running?", 502)
		return
	}
	w.WriteHeader(204)
}

// ---------- gamerule toggles ----------

// gamerules maps a world's family-friendly toggles to the console commands
// that realize them. Every rule is always emitted — including the vanilla
// value when a toggle is off — so unchecking a box in the panel actually
// reverts the world instead of leaving it however it last was.
func gamerules(w world) [][2]string {
	pick := func(on bool, yes, no string) string {
		if on {
			return yes
		}
		return no
	}
	return [][2]string{
		{"playersleepingpercentage", pick(w.OneSleep, "1", "100")},
		{"keepinventory", strconv.FormatBool(w.KeepInv)},
		{"mobgriefing", strconv.FormatBool(!w.NoMobGrief)},
		{"showcoordinates", strconv.FormatBool(w.ShowCoords)},
	}
}

var gameruleRetryDelay = 5 * time.Second

// background runs work that outlives the request. A var so tests can run it
// inline rather than leak goroutines into the next test.
var background = func(f func()) { go f() }

// applyGamerules pushes the world's toggles once the server is up. Async
// because a booting world takes ~30s to accept console commands; gamerules
// persist in the world save, so re-applying on every lifecycle event is
// harmless and keeps the panel's checkboxes authoritative.
func applyGamerules(name string) {
	background(func() {
		for i := 0; i < 24; i++ { // up to ~2 minutes
			if worldStatus(name) == "running" {
				ws, err := load()
				if err != nil {
					log.Printf("gamerules on %s: %v", name, err)
					return
				}
				wd := findWorld(ws, name)
				if wd == nil {
					return
				}
				for _, g := range gamerules(*wd) {
					if err := sendCommand(name, []string{"gamerule", g[0], g[1]}); err != nil {
						log.Printf("gamerule %s %s on %s: %v", g[0], g[1], name, err)
					}
				}
				return
			}
			time.Sleep(gameruleRetryDelay)
		}
	})
}

// ---------- backups ----------

type backupView struct{ File, When, Size string }

// backupWorld makes an on-demand backup. Like Clone, it cold-copies (stop,
// copy, restart) rather than using Bedrock's save-hold/query/resume protocol
// — simpler and already trusted elsewhere in this codebase; the tradeoff is
// a few seconds of downtime for a running world.
func backupWorld(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("name")
	if _, wd := authWorld(w, r, name); wd == nil {
		return
	}
	wasRunning := worldStatus(name) == "running"
	if wasRunning {
		docker("stop", "mc-"+name)
	}
	dir := filepath.Join(dataDir, "_backups", name)
	os.MkdirAll(dir, 0o775)
	dest := filepath.Join(dir, time.Now().Format("20060102-150405")+".tar.gz")
	err := tarGzDir(filepath.Join(dataDir, name), dest)
	if wasRunning {
		docker("start", "mc-"+name)
	}
	if err != nil {
		os.Remove(dest)
		log.Printf("backup %s: %v", name, err)
		http.Error(w, "backup failed", 500)
		return
	}
	own(dir)
	pruneBackups(dir, backupKeep)
	back(w, r)
}

var backupFileRe = regexp.MustCompile(`^\d{8}-\d{6}\.tar\.gz$`)

func downloadBackup(w http.ResponseWriter, r *http.Request) {
	name, file := r.PathValue("name"), r.PathValue("file")
	if _, wd := authWorld(w, r, name); wd == nil {
		return
	}
	if !backupFileRe.MatchString(file) {
		http.Error(w, "bad filename", 400)
		return
	}
	w.Header().Set("Content-Disposition", `attachment; filename="`+name+"-"+file+`"`)
	http.ServeFile(w, r, filepath.Join(dataDir, "_backups", name, file))
}

func deleteBackup(w http.ResponseWriter, r *http.Request) {
	name, file := r.PathValue("name"), r.PathValue("file")
	if _, wd := authWorld(w, r, name); wd == nil {
		return
	}
	if !backupFileRe.MatchString(file) {
		http.Error(w, "bad filename", 400)
		return
	}
	os.Remove(filepath.Join(dataDir, "_backups", name, file))
	back(w, r)
}

// listBackups returns a world's backups, newest first, for the detail page.
func listBackups(name string) []backupView {
	entries, err := os.ReadDir(filepath.Join(dataDir, "_backups", name))
	if err != nil {
		return nil
	}
	var out []backupView
	for _, e := range entries {
		if e.IsDir() || !backupFileRe.MatchString(e.Name()) {
			continue
		}
		info, err := e.Info()
		if err != nil {
			continue
		}
		out = append(out, backupView{File: e.Name(),
			When: info.ModTime().Format("Jan 2 15:04"), Size: humanSize(info.Size())})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].File > out[j].File })
	return out
}

// pruneBackups keeps only the `keep` most recent backups in dir (filenames
// are timestamps, so lexicographic order is chronological order).
func pruneBackups(dir string, keep int) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return
	}
	var files []string
	for _, e := range entries {
		if !e.IsDir() && backupFileRe.MatchString(e.Name()) {
			files = append(files, e.Name())
		}
	}
	sort.Strings(files)
	for len(files) > keep {
		os.Remove(filepath.Join(dir, files[0]))
		files = files[1:]
	}
}

func humanSize(n int64) string {
	if n < 1024 {
		return fmt.Sprintf("%d B", n)
	}
	div, exp := int64(1024), 0
	for m := n / 1024; m >= 1024; m /= 1024 {
		div *= 1024
		exp++
	}
	return fmt.Sprintf("%.1f %ciB", float64(n)/float64(div), "KMGTPE"[exp])
}

// tarGzDir writes a gzip-compressed tarball of srcDir's contents to
// destFile. Close errors (e.g. a full disk truncating the write) are
// surfaced rather than swallowed, since a "successful" backup that's
// actually corrupt would be worse than an obvious failure.
func tarGzDir(srcDir, destFile string) (err error) {
	f, err := os.Create(destFile)
	if err != nil {
		return err
	}
	defer func() {
		if cerr := f.Close(); err == nil {
			err = cerr
		}
	}()

	gz := gzip.NewWriter(f)
	tw := tar.NewWriter(gz)
	walkErr := filepath.Walk(srcDir, func(path string, info os.FileInfo, ferr error) error {
		if ferr != nil {
			return ferr
		}
		rel, relErr := filepath.Rel(srcDir, path)
		if relErr != nil || rel == "." {
			return relErr
		}
		hdr, hErr := tar.FileInfoHeader(info, "")
		if hErr != nil {
			return hErr
		}
		hdr.Name = rel
		if info.IsDir() {
			hdr.Name += "/"
		}
		if wErr := tw.WriteHeader(hdr); wErr != nil {
			return wErr
		}
		if !info.Mode().IsRegular() {
			return nil
		}
		file, oErr := os.Open(path)
		if oErr != nil {
			return oErr
		}
		defer file.Close()
		_, cErr := io.Copy(tw, file)
		return cErr
	})
	if walkErr != nil {
		tw.Close()
		gz.Close()
		return walkErr
	}
	if err := tw.Close(); err != nil {
		return err
	}
	return gz.Close()
}

// ---------- helpers ----------
func getenv(k, def string) string {
	if v := os.Getenv(k); v != "" {
		return v
	}
	return def
}

func getenvInt(k string, def int) int {
	if n, err := strconv.Atoi(os.Getenv(k)); err == nil {
		return n
	}
	return def
}

func getenvBool(k string, def bool) bool {
	switch strings.ToLower(os.Getenv(k)) {
	case "true", "1", "yes":
		return true
	case "false", "0", "no":
		return false
	}
	return def
}

func contains(xs []string, s string) bool {
	for _, x := range xs {
		if x == s {
			return true
		}
	}
	return false
}

func formOr(r *http.Request, key, def string) string {
	if v := r.FormValue(key); v != "" {
		return v
	}
	return def
}

func formInt(r *http.Request, key string, def int) int {
	if n, err := strconv.Atoi(r.FormValue(key)); err == nil {
		return n
	}
	return def
}

func clamp(n, lo, hi int) int {
	return max(lo, min(hi, n))
}

// ---------- app icon + manifest (Add to Home Screen) ----------
// The icon is drawn in code — a 16×16 pixel-art mountain scene scaled up —
// so the binary ships zero image assets.
func genIcon(px int) []byte {
	const n = 16
	sky := color.NRGBA{0x8c, 0xc6, 0xe8, 0xff}
	snow := color.NRGBA{0xf4, 0xf6, 0xf2, 0xff}
	stone := color.NRGBA{0x8e, 0x8e, 0x85, 0xff}
	grass := color.NRGBA{0x4c, 0x9a, 0x2e, 0xff}
	grassD := color.NRGBA{0x3a, 0x7a, 0x21, 0xff}
	dirt := color.NRGBA{0x8a, 0x5a, 0x32, 0xff}
	dirtD := color.NRGBA{0x75, 0x49, 0x2a, 0xff}
	img := image.NewNRGBA(image.Rect(0, 0, px, px))
	s := px / n
	for gy := 0; gy < n; gy++ {
		for gx := 0; gx < n; gx++ {
			c := sky
			dx := gx - 8
			if dx < 0 {
				dx = -dx
			}
			switch {
			case gy >= 13:
				c = dirtD
				if (gx+gy)%2 == 0 {
					c = dirt
				}
			case gy == 12:
				c = dirt
			case gy == 11:
				c = grassD
			case gy == 10:
				c = grass
			case gy >= 3 && dx <= gy-3: // the mountain, snow-capped
				c = stone
				if gy <= 5 {
					c = snow
				}
			}
			for y := gy * s; y < (gy+1)*s; y++ {
				for x := gx * s; x < (gx+1)*s; x++ {
					img.SetNRGBA(x, y, c)
				}
			}
		}
	}
	var buf bytes.Buffer
	png.Encode(&buf, img)
	return buf.Bytes()
}

var icon192, icon512 = genIcon(192), genIcon(512)

func servePNG(b []byte) http.HandlerFunc {
	return func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "image/png")
		w.Header().Set("Cache-Control", "public, max-age=86400")
		w.Write(b)
	}
}

func manifest(w http.ResponseWriter, _ *http.Request) {
	w.Header().Set("Content-Type", "application/manifest+json")
	json.NewEncoder(w).Encode(map[string]any{
		"name": "homerealm", "short_name": "homerealm",
		"start_url": "/", "display": "standalone",
		"background_color": "#eff0e2", "theme_color": "#4c9a2e",
		"icons": []map[string]string{
			{"src": "/icon-192.png", "sizes": "192x192", "type": "image/png"},
			{"src": "/icon-512.png", "sizes": "512x512", "type": "image/png"},
		},
	})
}

// ---------- main ----------

// csrfSafe guards against cross-site request forgery. Because the panel
// authorizes by ambient Tailscale identity (the request's source IP), the
// browser is a confused deputy: without this check, any web page a tailnet
// user visits could auto-submit a form — or a simple cross-origin fetch — to
// the panel and act with the victim's privileges. Browsers always send
// Sec-Fetch-Site, and cross-origin requests also carry Origin; the CLI and
// curl send neither, so non-browser clients are unaffected.
func csrfSafe(r *http.Request) bool {
	switch r.Header.Get("Sec-Fetch-Site") {
	case "same-origin", "none":
		return true
	case "cross-site", "same-site":
		return false
	}
	// No Sec-Fetch-Site (older or non-browser client): if an Origin is present
	// it must match the request host; otherwise allow it (e.g. curl, the CLI).
	if o := r.Header.Get("Origin"); o != "" {
		u, err := url.Parse(o)
		if err != nil || !strings.EqualFold(u.Host, r.Host) {
			return false
		}
	}
	return true
}

// guardCSRF rejects state-changing cross-site requests before they reach a
// handler. Safe methods (GET/HEAD/OPTIONS) pass through untouched.
func guardCSRF(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.Method {
		case http.MethodGet, http.MethodHead, http.MethodOptions:
		default:
			if !csrfSafe(r) {
				http.Error(w, "cross-site request blocked", http.StatusForbidden)
				return
			}
		}
		next.ServeHTTP(w, r)
	})
}

func routes() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /", index)
	mux.HandleFunc("GET /world/{name}", worldDetail)
	mux.HandleFunc("GET /api/worlds", apiWorlds)
	mux.HandleFunc("GET /api/version", apiVersion)
	mux.HandleFunc("GET /icon-192.png", servePNG(icon192))
	mux.HandleFunc("GET /icon-512.png", servePNG(icon512))
	mux.HandleFunc("GET /apple-touch-icon.png", servePNG(icon192))
	mux.HandleFunc("GET /manifest.webmanifest", manifest)
	mux.HandleFunc("POST /new", newWorld)
	mux.HandleFunc("POST /settings/{name}", settings)
	mux.HandleFunc("POST /permission/{name}", permission)
	mux.HandleFunc("POST /clone/{name}", clone)
	mux.HandleFunc("POST /delete/{name}", deleteWorld)
	mux.HandleFunc("POST /start/{name}", start)
	mux.HandleFunc("POST /stop/{name}", stop)
	mux.HandleFunc("POST /restart/{name}", restart)
	mux.HandleFunc("POST /update/{name}", updateWorld)
	mux.HandleFunc("GET /console/{name}", consoleStream)
	mux.HandleFunc("POST /command/{name}", command)
	mux.HandleFunc("POST /backup/{name}", backupWorld)
	mux.HandleFunc("GET /backup/{name}/{file}", downloadBackup)
	mux.HandleFunc("POST /backup/{name}/{file}/delete", deleteBackup)
	return guardCSRF(mux)
}

func main() {
	log.SetFlags(log.LstdFlags)
	if len(admins) == 0 {
		log.Printf("WARNING: PANEL_ADMINS is empty — every tailnet user is a full admin. Set PANEL_ADMINS to restrict who can manage worlds.")
	}
	for _, d := range []string{dataDir, tsStateRoot, filepath.Join(tsStateRoot, "panel")} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			log.Fatalf("mkdir %s: %v", d, err)
		}
	}
	mux := routes()

	// Optional plain-HTTP LAN listener (for the CLI and non-Tailscale devices
	// at home). The tailnet is the primary, authenticated front door.
	if panelLAN {
		go func() {
			log.Printf("panel (LAN) listening on :%d", panelPort)
			if err := http.ListenAndServe(fmt.Sprintf(":%d", panelPort), mux); err != nil {
				log.Printf("LAN listener: %v", err)
			}
		}()
	}

	ts := &tsnet.Server{
		Hostname: tsHostname,
		Dir:      filepath.Join(tsStateRoot, "panel"),
		AuthKey:  tsAuthKey,
		UserLogf: log.Printf,
		Logf:     func(string, ...any) {}, // quiet the debug firehose
	}
	defer ts.Close()

	var err error
	localClient, err = ts.LocalClient()
	if err != nil {
		log.Fatalf("tsnet local client: %v", err)
	}

	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
		defer cancel()
		st, err := ts.Up(ctx)
		if err != nil {
			log.Printf("tailnet not up yet: %v (if there's a login URL above, open it)", err)
			return
		}
		log.Printf("panel on your tailnet: https://%s", strings.TrimSuffix(st.Self.DNSName, "."))
	}()

	// HTTPS with automatic Tailscale certs, HTTP alongside for tailnets
	// without HTTPS enabled.
	go func() {
		ln, err := ts.ListenTLS("tcp", ":443")
		if err != nil {
			log.Printf("tailnet HTTPS unavailable: %v", err)
			return
		}
		if err := http.Serve(ln, mux); err != nil {
			log.Printf("tailnet HTTPS listener: %v", err)
		}
	}()
	ln, err := ts.Listen("tcp", ":80")
	if err != nil {
		log.Fatalf("tsnet listen: %v", err)
	}
	if err := http.Serve(ln, mux); err != nil && !errors.Is(err, http.ErrServerClosed) {
		log.Fatalf("tailnet listener: %v", err)
	}
}
