package main

import (
	"encoding/json"
	"net/http"
	"os"
	"regexp"
	"strconv"
	"strings"
	"testing"
)

// Fuzz targets for the inputs the panel doesn't control. The f.Add seeds run
// as ordinary cases under `go test`; CI's fuzz job explores further. Targets
// must stay free of docker and network calls.

func FuzzParsePlayers(f *testing.F) {
	for _, s := range []string{
		"",
		"[INFO] Player connected: Steve, xuid: 2535400000000001\n",
		"Player connected: a\nPlayer connected: b, xuid: 123456",
		"Player connected: a\r\nPlayer connected: b, xuid: 123456\r\n",
		"Player connected: , xuid: 1",
		"Player connected: x, xuid: abc",
	} {
		f.Add(s)
	}
	digits := regexp.MustCompile(`^[0-9]+$`)
	f.Fuzz(func(t *testing.T, logs string) {
		for xuid, name := range parsePlayers(logs) {
			if !digits.MatchString(xuid) {
				t.Errorf("xuid %q is not all digits", xuid)
			}
			if strings.ContainsAny(name, "\r\n") {
				t.Errorf("name %q spans lines", name)
			}
		}
	})
}

func FuzzComposeSeed(f *testing.F) {
	setupTest(f)
	generate := func(tb testing.TB, seed string) string {
		tb.Helper()
		w := defaultWorld("fuzz", 19132, "", "survival")
		w.Seed = seed
		// Not save(): it syncs to disk every time, which left the fuzzer with
		// only a hundred or so runs a second.
		manifest, err := json.Marshal([]world{w})
		if err != nil {
			tb.Fatal(err)
		}
		if err := os.WriteFile(worldsFile, manifest, 0o644); err != nil {
			tb.Fatal(err)
		}
		if err := regen(); err != nil {
			tb.Fatal(err)
		}
		b, err := os.ReadFile(composeFile)
		if err != nil {
			tb.Fatal(err)
		}
		return string(b)
	}
	const key = ", LEVEL_SEED: "
	plain := generate(f, "")
	if strings.Contains(plain, key) {
		f.Fatalf("a world without a seed got one:\n%s", plain)
	}

	for _, s := range []string{
		"12345", "${TS_AUTHKEY}", "$", "$$", `"`, `\`, `" }`, key,
		"a\nservices: {}", "a\r\nb", "\u0085\u2028\u2029", "\x00\xff", "# not a comment",
	} {
		f.Add(s)
	}
	f.Fuzz(func(t *testing.T, seed string) {
		if seed == "" {
			return // no LEVEL_SEED entry; that's the baseline above
		}
		got := generate(t, seed)
		before, rest, ok := strings.Cut(got, key)
		if !ok {
			t.Fatalf("no LEVEL_SEED entry:\n%s", got)
		}
		quoted, err := strconv.QuotedPrefix(rest)
		if err != nil {
			t.Fatalf("LEVEL_SEED value is not a quoted string: %v\n%s", err, got)
		}
		// Everything outside the value must be untouched by the seed...
		if before+rest[len(quoted):] != plain {
			t.Fatalf("seed %q changed the file outside its own value:\n%s", seed, got)
		}
		// ...and the value must stay on one line (YAML 1.1 also breaks lines
		// at NEL, LS and PS), with every $ doubled so compose reads it literally.
		if strings.ContainsAny(quoted, "\n\r\u0085\u2028\u2029") {
			t.Errorf("seed %q added a line: %q", seed, quoted)
		}
		if strings.Contains(strings.ReplaceAll(quoted, "$$", ""), "$") {
			t.Errorf("seed %q left an unescaped $: %s", seed, quoted)
		}
		// Compare with the stored seed: saving as JSON replaces invalid UTF-8.
		ws, err := load()
		if err != nil {
			t.Fatal(err)
		}
		val, err := strconv.Unquote(quoted)
		if stored := ws[0].Seed; err != nil || strings.ReplaceAll(val, "$$", "$") != stored {
			t.Errorf("seed %q does not read back from %s (%v)", stored, quoted, err)
		}
	})
}

func FuzzLoadManifest(f *testing.F) {
	setupTest(f)
	orig := discovery
	f.Cleanup(func() { discovery = orig })

	for _, s := range []string{
		"", "null", "{}", "[]", "[null]", "[{}]", `[{"name":`,
		`[{"name":"a","port":19132,"mode":"survival","ip":"192.168.1.250","seed":"x"}]`,
		`[{"port":-1,"ip":"."},{"port":9223372036854775807,"ip":"no-dots"}]`,
		`[{"port":"19132"}]`, `[{"port":1e99}]`, "\xff\xfe",
	} {
		f.Add([]byte(s))
	}
	f.Fuzz(func(t *testing.T, manifest []byte) {
		if err := os.WriteFile(worldsFile, manifest, 0o644); err != nil {
			t.Fatal(err)
		}
		// The LAN-IP code only runs with discovery on. Reaching the end
		// without a panic is the whole assertion.
		for _, discovery = range []bool{false, true} {
			regen()
			ws, _ := load() // most inputs are damaged manifests, so errors are fine
			alloc(ws)
		}
	})
}

func FuzzCSRFSafe(f *testing.F) {
	for _, s := range [][2]string{
		{"https://evil.example", "homerealm"},
		{"http://homerealm", "homerealm"},
		{"http://HomeRealm:8090", "homerealm:8090"},
		{"http://homerealm:8091", "homerealm:8090"},
		{"https://homerealm.evil.example", "homerealm"},
		{"https://evilhomerealm", "homerealm"},
		{"https://homerealm@evil.example", "homerealm"},
		{"https://evil.example/homerealm", "homerealm"},
		{"https://evil.example?//homerealm", "homerealm"},
		{"http://[::1]:8090", "[::1]:8090"},
		{"null", "homerealm"},
		{"homerealm", "homerealm"},
		{"://", "homerealm"},
	} {
		f.Add(s[0], s[1])
	}
	// Hosts a browser can actually send. In particular it never sends an
	// empty one, which would "match" a hostless Origin such as "null".
	hostRe := regexp.MustCompile(`^[A-Za-z0-9._:\[\]-]+$`)
	f.Fuzz(func(t *testing.T, origin, host string) {
		if origin == "" || !hostRe.MatchString(host) {
			t.Skip()
		}
		// Work out the origin's host without url.Parse, which is what
		// csrfSafe itself relies on.
		_, authority, _ := strings.Cut(origin, "//")
		if i := strings.IndexAny(authority, "/?#"); i >= 0 {
			authority = authority[:i]
		}
		originHost := authority[strings.LastIndex(authority, "@")+1:]
		if strings.EqualFold(originHost, host) {
			return
		}
		r := &http.Request{Host: host, Header: http.Header{"Origin": {origin}}}
		if csrfSafe(r) {
			t.Errorf("Origin %q accepted for host %q", origin, host)
		}
	})
}
