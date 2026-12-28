package main

import (
	"bytes"
	"errors"
	"net/http"
	"net/http/httptest"
	"os/exec"
	"sync/atomic"
	"testing"
)

// runCLI runs ../cli/mc-world against the panel at url.
func runCLI(t *testing.T, url string, args ...string) (stdout, stderr string, exit int) {
	t.Helper()
	cmd := exec.Command("../cli/mc-world", args...)
	// no_proxy so a developer's proxy settings can't intercept the stub server.
	cmd.Env = append(cmd.Environ(), "MC_PANEL_URL="+url, "no_proxy=*")
	var out, errOut bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &errOut
	err := cmd.Run()
	var ee *exec.ExitError
	if err != nil && !errors.As(err, &ee) {
		t.Fatalf("run mc-world: %v", err)
	}
	return out.String(), errOut.String(), cmd.ProcessState.ExitCode()
}

// Scripts and cron jobs rely on the exit code: only the panel's 302 is success.
func TestCLIExitCode(t *testing.T) {
	for _, tool := range []string{"bash", "curl"} {
		if _, err := exec.LookPath(tool); err != nil {
			t.Skipf("mc-world needs %s", tool)
		}
	}
	const refused = "http://127.0.0.1:1" // nothing listens here
	cmds := []struct {
		args             []string
		path, ok, failed string
	}{
		{[]string{"new", "sky", "creative"}, "/new", "world 'sky' starting (see panel for port)\n", "failed (exists? bad name?)\n"},
		{[]string{"start", "sky"}, "/start/sky", "start sky: ok\n", "start sky: failed\n"},
		{[]string{"stop", "sky"}, "/stop/sky", "stop sky: ok\n", "stop sky: failed\n"},
		{[]string{"restart", "sky"}, "/restart/sky", "restart sky: ok\n", "restart sky: failed\n"},
		{[]string{"delete", "sky"}, "/delete/sky", "delete sky: ok\n", "delete sky: failed\n"},
	}
	for _, c := range cmds {
		t.Run(c.args[0], func(t *testing.T) {
			var reply atomic.Int32 // status to send; 0 drops the connection
			var got atomic.Value   // last request seen
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				got.Store(r.Method + " " + r.URL.Path)
				status := int(reply.Load())
				if status == 0 {
					panic(http.ErrAbortHandler)
				}
				w.WriteHeader(status)
			}))
			defer srv.Close()

			check := func(name, url string, wantOut, wantErr string, wantExit int) {
				t.Helper()
				out, errOut, exit := runCLI(t, url, c.args...)
				if out != wantOut || errOut != wantErr || exit != wantExit {
					t.Errorf("%s: stdout %q, stderr %q, exit %d; want %q, %q, %d",
						name, out, errOut, exit, wantOut, wantErr, wantExit)
				}
			}
			for _, status := range []int{200, 302, 303, 400, 403, 404, 500} {
				reply.Store(int32(status))
				name := http.StatusText(status)
				if status == 302 {
					check(name, srv.URL, c.ok, "", 0)
				} else {
					check(name, srv.URL, "", c.failed, 1)
				}
				if want := "POST " + c.path; got.Load() != want {
					t.Errorf("%s: request %q, want %q", name, got.Load(), want)
				}
			}
			reply.Store(0)
			check("dropped connection", srv.URL, "", c.failed, 1)
			check("refused connection", refused, "", c.failed, 1)
		})
	}
}
