package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"net/http/pprof"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/2SSK/tops/internal/term"
)

// usageWhat is err's What when it is a usage error, else "".
func usageWhat(err error) string {
	var ue *term.UserError
	if !errors.As(err, &ue) || ue.Code != "usage.invalid" {
		return ""
	}
	return ue.What
}

// TestPprofNode: the role must be one, --node given, one of the environment's, and running it;
// all before anything is dialled.
func TestPprofNode(t *testing.T) {
	env := labEnv(t)
	for _, c := range []struct{ role, node, want string }{
		{"ui", "vps-01", "ui is not a role"},
		{"history", "", "pprof takes --node"},
		{"history", "vps-09", "--node vps-09 is not a node of lab"},
		{"history", "vps-03", "vps-03 does not run history"},
	} {
		if _, err := pprofNode(env, c.role, c.node); !strings.Contains(usageWhat(err), c.want) {
			t.Errorf("%s on %q: %v", c.role, c.node, err)
		}
	}
	if n, err := pprofNode(env, "matching", "vps-03"); err != nil || n.Name != "vps-03" || n.Address == "" {
		t.Errorf("matching on vps-03: %+v, %v", n, err)
	}
}

// TestPprofDocument: a profile is cpu or heap; a heap profile refuses --seconds; a cpu
// profile's are within 1 and 300.
func TestPprofDocument(t *testing.T) {
	env := labEnv(t)
	for _, c := range []struct {
		args    []string
		seconds int
		set     bool
		want    string
	}{
		{[]string{"history", "block"}, 30, false, "block is not a profile"},
		{[]string{"history", "heap"}, 10, true, "--seconds is for a cpu profile"},
		{[]string{"history", "cpu"}, 0, true, "--seconds 0 is not within 1 and 300"},
		{[]string{"history"}, 301, true, "--seconds 301 is not within 1 and 300"},
	} {
		if _, err := pprofDocument(env, pprofFlags{node: "vps-01", seconds: c.seconds}, c.args, c.set); !strings.Contains(usageWhat(err), c.want) {
			t.Errorf("%v --seconds %d: %v", c.args, c.seconds, err)
		}
	}
}

// TestPprofDefaults: cpu for 30 s unless asked; heap without seconds.
func TestPprofDefaults(t *testing.T) {
	env := labEnv(t)
	doc, err := pprofDocument(env, pprofFlags{node: "vps-03", seconds: 30}, []string{"matching"}, false)
	if err != nil || doc.Profile != "cpu" || doc.Seconds != 30 || doc.Node != "vps-03" || doc.Kind != "Profile" || doc.Cluster != "tops-e2e" {
		t.Errorf("default: %+v, %v", doc, err)
	}
	if doc, err = pprofDocument(env, pprofFlags{node: "vps-01", seconds: 30}, []string{"history", "heap"}, false); err != nil || doc.Profile != "heap" || doc.Seconds != 0 {
		t.Errorf("heap: %+v, %v", doc, err)
	}
}

// pprofServer is a role's pprof port as net/http/pprof serves it, and the paths it was asked.
func pprofServer(t *testing.T) (dialFunc, *[]string) {
	t.Helper()
	var asked []string
	mux := http.NewServeMux()
	mux.Handle("/debug/pprof/heap", pprof.Handler("heap"))
	mux.HandleFunc("/debug/pprof/profile", pprof.Profile)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		asked = append(asked, r.URL.RequestURI())
		mux.ServeHTTP(w, r)
	}))
	t.Cleanup(srv.Close)
	return func(ctx context.Context, network, addr string) (net.Conn, error) {
		if addr != "127.0.0.1:7934" {
			t.Errorf("dialled %s, want history's pprof port", addr)
		}
		return (&net.Dialer{}).DialContext(ctx, network, srv.Listener.Addr().String())
	}, &asked
}

// TestSaveProfile: both kinds are fetched from the role's port and written whole, gzipped as
// go tool pprof reads them; the cpu profile asks for its seconds.
func TestSaveProfile(t *testing.T) {
	dial, asked := pprofServer(t)
	dir := t.TempDir()
	for _, c := range []struct {
		profile string
		seconds int
		path    string
	}{{"heap", 0, "/debug/pprof/heap"}, {"cpu", 1, "/debug/pprof/profile?seconds=1"}} {
		doc := &profileDocument{Node: "vps-01", Role: "history", Profile: c.profile, Seconds: c.seconds, Path: filepath.Join(dir, c.profile+".pb.gz")}
		n, err := saveProfile(t.Context(), dial, 7934, doc)
		data, rerr := os.ReadFile(doc.Path)
		if err != nil || rerr != nil || n == 0 || int64(len(data)) != n || !bytes.HasPrefix(data, []byte{0x1f, 0x8b}) {
			t.Errorf("%s: %d bytes, %v, %v", c.profile, n, err, rerr)
		}
		if last := (*asked)[len(*asked)-1]; last != c.path {
			t.Errorf("%s: asked %s, want %s", c.profile, last, c.path)
		}
	}
	if left := files(t, dir); len(left) != 2 {
		t.Errorf("left %v, want the two profiles only", left)
	}
}

// TestSaveProfileFails: a port that refuses, says no, or sends nothing leaves no file, not
// even the temporary one; a tunnel that fails is ssh.tunnel_failed, as the node said it.
func TestSaveProfileFails(t *testing.T) {
	for name, handler := range map[string]http.HandlerFunc{
		"not 200": func(w http.ResponseWriter, _ *http.Request) {
			http.Error(w, "profile duration exceeds server's WriteTimeout", http.StatusBadRequest)
		},
		"empty": func(http.ResponseWriter, *http.Request) {},
	} {
		srv := httptest.NewServer(handler)
		dial := func(ctx context.Context, network, _ string) (net.Conn, error) {
			return (&net.Dialer{}).DialContext(ctx, network, srv.Listener.Addr().String())
		}
		dir := t.TempDir()
		doc := &profileDocument{Node: "vps-01", Role: "history", Profile: "heap", Path: filepath.Join(dir, "heap.pb.gz")}
		_, err := saveProfile(t.Context(), dial, 7934, doc)
		if err == nil || len(files(t, dir)) != 0 {
			t.Errorf("%s: %v, left %v", name, err, files(t, dir))
		}
		if name == "not 200" && !strings.Contains(err.Error(), "WriteTimeout") {
			t.Errorf("not 200: %v does not say what the port said", err)
		}
		srv.Close()
	}
	refused := func(context.Context, string, string) (net.Conn, error) {
		return nil, &term.UserError{Code: "ssh.tunnel_failed", What: "cannot reach 127.0.0.1:7934 on vps-01"}
	}
	dir := t.TempDir()
	_, err := saveProfile(t.Context(), refused, 7934, &profileDocument{Profile: "heap", Path: filepath.Join(dir, "heap.pb.gz")})
	if codeOf(err) != "ssh.tunnel_failed" || len(files(t, dir)) != 0 {
		t.Errorf("refused: %v", err)
	}
}

// TestPprofOutput: the page names the file and how to open it; the notice says how long a cpu
// profile takes; --json is the Profile document.
func TestPprofOutput(t *testing.T) {
	doc := &profileDocument{Kind: "Profile", TopsVersion: "0.5.0", Env: "lab", Cluster: "tops-e2e", Node: "vps-01", Role: "history", Profile: "cpu", Seconds: 30,
		Path: "/work/pprof-vps-01-history-cpu-20261023T153012Z.pb.gz", Bytes: 421_000}
	want := "✓ wrote pprof-vps-01-history-cpu-20261023T153012Z.pb.gz (412 KiB)\n  open with: go tool pprof -http=: pprof-vps-01-history-cpu-20261023T153012Z.pb.gz\n"
	if got := pprofPage(doc, term.Style{Unicode: true}); got != want {
		t.Errorf("page:\n%s\nwant:\n%s", got, want)
	}
	if got := profileNotice(doc); got != "cpu profile of history on vps-01 for 30s …" {
		t.Errorf("cpu notice: %s", got)
	}
	if got := profileNotice(&profileDocument{Node: "vps-01", Role: "history", Profile: "heap"}); got != "heap profile of history on vps-01 …" {
		t.Errorf("heap notice: %s", got)
	}
	var b bytes.Buffer
	if err := term.WriteJSON(&b, doc); err != nil {
		t.Fatal(err)
	}
	var got map[string]any
	if err := json.Unmarshal(b.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	for key, v := range map[string]any{"kind": "Profile", "node": "vps-01", "role": "history", "profile": "cpu", "seconds": 30.0, "path": doc.Path, "bytes": 421000.0} {
		if got[key] != v {
			t.Errorf("%s: %v, want %v", key, got[key], v)
		}
	}
}

// files is the names in dir.
func files(t *testing.T, dir string) []string {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, e := range entries {
		names = append(names, e.Name())
	}
	return names
}
