package serve_test

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"
	"unicode"
)

// The server binary under test, settled once for the whole package.
//
// ROTA_BIN names it: an absolute path to a binary whose version prints
// "rota <version>". Given one, the package builds nothing and runs that
// file, and a value that is not absolute or a binary that does not answer
// so stops the package with "ROTA_BIN=<value>: <reason>" before any test
// runs, so a wrong binary fails rather than skips.
//
// Unset or empty, the pinned module's cmd/rota is built by import path. A
// build failure is then remembered rather than fatal, so every test can
// skip with the reason instead of the package refusing to run.
var (
	rotaBin    string
	binVersion string
	buildErr   error
)

func TestMain(m *testing.M) {
	if bin := os.Getenv("ROTA_BIN"); bin != "" {
		v, err := givenBin(bin)
		if err != nil {
			fmt.Fprintf(os.Stderr, "ROTA_BIN=%s: %v\n", bin, err)
			os.Exit(1)
		}
		rotaBin, binVersion = bin, v
		os.Exit(m.Run())
	}
	dir, err := os.MkdirTemp("", "rota-serve-*")
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	rotaBin = filepath.Join(dir, "rota")
	build := exec.Command("go", "build", "-o", rotaBin, "github.com/professor93/rota/cmd/rota")
	if out, err := build.CombinedOutput(); err != nil {
		buildErr = fmt.Errorf("building the pinned rota binary: %v\n%s", err, out)
	} else if v, err := versionOf(rotaBin); err != nil {
		buildErr = err
	} else {
		binVersion = v
	}
	code := m.Run()
	os.RemoveAll(dir)
	os.Exit(code)
}

// givenBin is the version of the binary ROTA_BIN names, or why it cannot
// be the one under test.
func givenBin(bin string) (string, error) {
	if !filepath.IsAbs(bin) {
		return "", errors.New("not an absolute path")
	}
	return versionOf(bin)
}

// versionOf is what bin's version prints after "rota".
func versionOf(bin string) (string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	var stdout, stderr bytes.Buffer
	cmd := exec.CommandContext(ctx, bin, "version")
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	cmd.WaitDelay = 5 * time.Second
	if err := cmd.Run(); err != nil {
		if ctx.Err() != nil {
			err = errors.New("timed out after 30s")
		}
		return "", fmt.Errorf("rota version: %v: %s", err, strings.TrimSpace(stderr.String()))
	}
	m := versionLine.FindStringSubmatch(stdout.String())
	if m == nil {
		return "", fmt.Errorf("rota version printed %q, want \"rota <version>\"", stdout.String())
	}
	return m[1], nil
}

// versionLine is the one line the program's version prints: "rota", a space,
// a semantic version (with an optional v and pre-release), a newline.
var versionLine = regexp.MustCompile(`^rota v?(\d+\.\d+\.\d+(?:-[0-9A-Za-z.-]+)?(?:\+[0-9A-Za-z.-]+)?)\n?$`)

// opts is what a test may vary about its server. Everything unset gets the
// default the tests share, so most tests pass opts{}.
type opts struct {
	accounts       string // raw accounts.json; empty means seed()
	claude, grok   string // fake CLI bodies; empty means claudeScript / grokScript
	root           bool   // confine paths to a fresh directory, exposed as server.root
	allowDangerous bool
	maxConcurrent  int
	timeout        time.Duration
	// env is added to the server's environment, which is otherwise only
	// what start gives it. For the few tests about what the server reads
	// from the world around it rather than from its store.
	env []string
	// config is a server.toml written beside the store and named with
	// --config. For the tests about a server configured by a file rather
	// than by a command line.
	config string
	// noToken leaves --token off, for a server whose token the file gives.
	noToken bool
	// args are appended to the command line as typed.
	args []string
	// ready is the path start waits on before handing the server over. The
	// default is "/", which a server with its playground routes off does
	// not answer.
	ready string
	// home is the store directory, for the few tests that need one at a
	// particular path, made with storeDir. The default is one inside this
	// test's own temporary directory, which is where every other test wants
	// it; the exception is the socket a local terminal is shared through,
	// whose address a temporary directory named after the test is usually
	// too long for.
	home string
}

// server is one running rota serve with its own store and fake CLIs.
type server struct {
	t      *testing.T
	url    string
	token  string
	home   string // ROTA_HOME
	root   string // the --root directory when opts.root was set
	config string // the server.toml when opts.config was set
	stderr *lockedBuffer
}

const token = "test-token"

// client keeps no connection alive. The default transport races a fresh
// dial against a connection being returned to its pool and parks the loser
// unused; the server then waits five seconds for that connection to say
// something before it will shut down, which is what the cleanup waits on.
var client = &http.Client{Transport: &http.Transport{DisableKeepAlives: true}}

// offline is the environment every rota this package runs starts with,
// before anything a test adds: a proxy on the loopback address that refuses
// every request, so nothing the program tries to reach — a pasted key's
// check against the API, say — ever leaves this machine, even when the
// program does what a test says it must not. A test that wants to see what
// was asked passes a proxy of its own, which comes later and so wins.
var offline = sync.OnceValue(func() []string {
	_, url, _, err := refusing()
	if err != nil {
		panic(err)
	}
	return []string{"HTTPS_PROXY=" + url, "HTTP_PROXY=" + url}
})

// refusing is an HTTP proxy on the loopback address that answers every
// request with 502, so a request through it fails at once without anything
// leaving this machine. connects is every request line it was sent.
func refusing() (l net.Listener, url string, connects func() []string, err error) {
	l, err = net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return nil, "", nil, err
	}
	var mu sync.Mutex
	var seen []string
	go func() {
		for {
			c, err := l.Accept()
			if err != nil {
				return
			}
			go func() {
				defer c.Close()
				c.SetDeadline(time.Now().Add(5 * time.Second))
				line, _ := bufio.NewReader(c).ReadString('\n')
				mu.Lock()
				seen = append(seen, strings.TrimSpace(line))
				mu.Unlock()
				io.WriteString(c, "HTTP/1.1 502 Bad Gateway\r\nContent-Length: 0\r\n\r\n")
			}()
		}
	}()
	return l, "http://" + l.Addr().String(), func() []string {
		mu.Lock()
		defer mu.Unlock()
		return append([]string(nil), seen...)
	}, nil
}

// seed is the store every test starts from: grok first in the rotation on an
// API key, claude second on a token that never expires. Claude is metered,
// so it carries a reading fresh enough that the rotation's refresh skips it
// and nothing ever reaches the network.
func seed() string {
	return fmt.Sprintf(`{"ordered":true,"accounts":[
 {"id":1,"provider":"grok","email":"g@x","order":1,"token":{"accessToken":"xai-fake"}},
 {"id":2,"provider":"claude","email":"c@x","order":2,"quotaAt":%d,
  "quota":{"windows":[{"name":"five_hour","percent":10,"primary":true}]},
  "token":{"accessToken":"tok-claude","expiresAt":0}}]}`, time.Now().UnixMilli())
}

// claudeScript answers as the claude CLI does in print mode: stream-json
// gets an init and a text event before the result, plain json only the result.
// The result echoes what a test wants to see: the prompt read from stdin,
// the argv, and the working directory, each escaped for the JSON string it
// goes in, since an argument may hold JSON of its own (from 1.4.0-beta.11 a
// claude run's arguments end with --settings {"disableRemoteControl":true}
// while the account's Remote Control is off). sleep and exit shape the run.
func claudeScript(sleep string, exit int) string {
	s := "prompt=$(cat)\n"
	if sleep != "" {
		s += "sleep " + sleep + "\n"
	}
	return s + `j() { printf '%s' "$1" | sed 's/\\/\\\\/g; s/"/\\"/g'; }
case "$*" in *stream-json*)
printf '{"type":"system","subtype":"init","session_id":"s-fake"}\n'
printf '{"type":"assistant","session_id":"s-fake","message":{"role":"assistant","content":[{"type":"text","text":"streamed ARGS=%s"}]}}\n' "$(j "$*")"
;; esac
printf '{"type":"result","subtype":"success","is_error":false,"session_id":"s-fake","result":"PROMPT=%s ARGS=%s CWD=%s","num_turns":1,"total_cost_usd":0.01}\n' "$(j "$prompt")" "$(j "$*")" "$(j "$(pwd -P)")"
echo fake-stderr >&2
exit ` + strconv.Itoa(exit) + "\n"
}

// grokScript answers as the grok CLI does with --output-format json: one
// object, no type field, camelCase keys. The prompt arrives in a file named
// by --prompt-file, so the script finds that flag and reads it back.
func grokScript(sleep string) string {
	s := `cat >/dev/null
prompt=; want=0
for a in "$@"; do
  if [ "$want" = 1 ]; then prompt=$(cat "$a"); want=0; fi
  [ "$a" = --prompt-file ] && want=1
done
`
	if sleep != "" {
		s += "sleep " + sleep + "\n"
	}
	return s + `printf '{"text":"PROMPT=%s ARGS=%s","stopReason":"end_turn","sessionId":"01a00000-0000-7000-8000-000000000001","usage":{"input_tokens":14221},"num_turns":1,"total_cost_usd":0.030798}\n' "$prompt" "$*"
`
}

// storeDir makes a fresh store directory inside dir, under a name that is not
// plain ASCII. That name is what keeps every test off the macOS keychain: rota
// keeps no claude login in a home under such a path, because the keychain item
// Claude Code would keep it in cannot be named, so it runs the account on its
// token and asks the keychain nothing (docs/reference.md, "Your own login").
// Under a plain path each claude launch on a Mac would look for an item in the
// login keychain of whoever runs the tests. Elsewhere it is only a name.
func storeDir(t *testing.T, dir string) string {
	t.Helper()
	home := filepath.Join(dir, "störe")
	if err := os.Mkdir(home, 0o700); err != nil {
		t.Fatal(err)
	}
	return home
}

// start runs the pinned binary on a free loopback port with a private
// ROTA_HOME, the fake CLIs first on the child's PATH, and background refresh
// off. It returns once GET / answers and stops the process at cleanup.
func start(t *testing.T, o opts) *server {
	t.Helper()
	if buildErr != nil {
		t.Skip(buildErr)
	}
	home := o.home
	if home == "" {
		home = storeDir(t, t.TempDir())
	}
	if !strings.ContainsFunc(home, func(r rune) bool { return r > unicode.MaxASCII }) {
		t.Fatalf("the store %s is a plain ASCII path, which on macOS sends rota to the keychain; make it with storeDir", home)
	}
	if o.accounts == "" {
		o.accounts = seed()
	}
	if err := os.WriteFile(filepath.Join(home, "accounts.json"), []byte(o.accounts), 0o600); err != nil {
		t.Fatal(err)
	}
	if o.claude == "" {
		o.claude = claudeScript("", 0)
	}
	if o.grok == "" {
		o.grok = grokScript("")
	}
	bin := t.TempDir()
	for name, body := range map[string]string{"claude": o.claude, "grok": o.grok} {
		if err := os.WriteFile(filepath.Join(bin, name), []byte("#!/bin/sh\n"+body), 0o700); err != nil {
			t.Fatal(err)
		}
	}

	addr := freeAddr(t)
	args := []string{"serve", addr, "--refresh-every", "0"}
	if !o.noToken {
		args = append(args, "--token", token)
	}
	s := &server{t: t, url: "http://" + addr, token: token, home: home, stderr: &lockedBuffer{}}
	if o.config != "" {
		s.config = filepath.Join(t.TempDir(), "server.toml")
		// The file may hold a token, so rota refuses to read one anybody
		// else can: writing it any other way would test the refusal.
		if err := os.WriteFile(s.config, []byte(o.config), 0o600); err != nil {
			t.Fatal(err)
		}
		args = append(args, "--config", s.config)
	}
	if o.root {
		s.root = t.TempDir()
		args = append(args, "--root", s.root)
	}
	if o.allowDangerous {
		args = append(args, "--allow-dangerous")
	}
	if o.maxConcurrent > 0 {
		args = append(args, "--max-concurrent", strconv.Itoa(o.maxConcurrent))
	}
	if o.timeout > 0 {
		args = append(args, "--timeout", o.timeout.String())
	}
	args = append(args, o.args...)
	cmd := exec.Command(rotaBin, args...)
	// The child sees only what it needs: the fakes and the shell's own
	// tools, a private HOME so no real CLI configuration is read, the store,
	// and a proxy that lets nothing out. Nothing from this process's
	// environment leaks in.
	cmd.Env = []string{
		"PATH=" + bin + ":/usr/bin:/bin",
		"HOME=" + t.TempDir(),
		"ROTA_HOME=" + home,
	}
	if tmp := os.Getenv("TMPDIR"); tmp != "" {
		cmd.Env = append(cmd.Env, "TMPDIR="+tmp)
	}
	cmd.Env = append(cmd.Env, offline()...)
	cmd.Env = append(cmd.Env, o.env...)
	cmd.Stderr = s.stderr
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	exited := make(chan error, 1)
	go func() { exited <- cmd.Wait() }()
	// Registered after every TempDir above, so the process is gone before
	// its directories are removed.
	t.Cleanup(func() {
		_ = cmd.Process.Signal(syscall.SIGTERM)
		select {
		case <-exited:
		case <-time.After(5 * time.Second):
			_ = cmd.Process.Kill()
			<-exited
		}
	})

	ready := o.ready
	if ready == "" {
		ready = "/"
	}
	deadline := time.Now().Add(10 * time.Second)
	for {
		select {
		case err := <-exited:
			t.Fatalf("rota serve exited before answering: %v\n%s", err, s.stderr.String())
		default:
		}
		req, err := http.NewRequest("GET", s.url+ready, nil)
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Authorization", "Bearer "+s.token)
		if resp, err := client.Do(req); err == nil {
			resp.Body.Close()
			if resp.StatusCode == http.StatusOK {
				return s
			}
		}
		if time.Now().After(deadline) {
			t.Fatalf("rota serve never answered on %s\n%s", addr, s.stderr.String())
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// serveOnce runs rota serve to completion, for the arguments that make it
// print something and exit rather than listen. It returns everything the
// command wrote and the status it ended with.
func serveOnce(t *testing.T, home string, args ...string) (string, int) {
	t.Helper()
	return rotaIn(t, home, nil, append([]string{"serve"}, args...)...)
}

// rotaIn runs the binary under test to completion with a private HOME, the
// store in home and a proxy that lets nothing out, and returns everything it
// wrote and its exit status.
func rotaIn(t *testing.T, home string, env []string, args ...string) (string, int) {
	t.Helper()
	if buildErr != nil {
		t.Skip(buildErr)
	}
	cmd := exec.Command(rotaBin, args...)
	cmd.Env = append(append([]string{"PATH=/usr/bin:/bin", "HOME=" + t.TempDir(), "ROTA_HOME=" + home}, offline()...), env...)
	out, err := cmd.CombinedOutput()
	var exit *exec.ExitError
	switch {
	case err == nil:
		return string(out), 0
	case errors.As(err, &exit):
		return string(out), exit.ExitCode()
	}
	t.Fatalf("rota %s: %v", strings.Join(args, " "), err)
	return "", 0
}

// freeAddr picks a loopback port nothing is listening on right now.
func freeAddr(t *testing.T) string {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	return l.Addr().String()
}

// do sends one request carrying the server's token and returns the response
// with its body read. hdr pairs override headers; an empty value removes one.
func (s *server) do(method, path, body string, hdr ...string) (*http.Response, []byte) {
	s.t.Helper()
	return s.doCtx(context.Background(), method, path, body, hdr...)
}

func (s *server) doCtx(ctx context.Context, method, path, body string, hdr ...string) (*http.Response, []byte) {
	s.t.Helper()
	var r io.Reader
	if body != "" {
		r = strings.NewReader(body)
	}
	req, err := http.NewRequestWithContext(ctx, method, s.url+path, r)
	if err != nil {
		s.t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer "+s.token)
	req.Header.Set("Content-Type", "application/json")
	for i := 0; i+1 < len(hdr); i += 2 {
		if hdr[i+1] == "" {
			req.Header.Del(hdr[i])
			continue
		}
		req.Header.Set(hdr[i], hdr[i+1])
	}
	resp, err := client.Do(req)
	if err != nil {
		s.t.Fatalf("%s %s: %v", method, path, err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	return resp, raw
}

// object decodes a JSON object reply, failing the test on anything else.
func object(t *testing.T, raw []byte) map[string]any {
	t.Helper()
	var doc map[string]any
	if err := json.Unmarshal(raw, &doc); err != nil {
		t.Fatalf("not a JSON object: %v\n%s", err, raw)
	}
	return doc
}

// accountView is the listing row as GET /v1/accounts renders it.
type accountView struct {
	ID        int     `json:"id"`
	Provider  string  `json:"provider"`
	Email     string  `json:"email"`
	Status    string  `json:"status"`
	Order     int     `json:"order"`
	Threshold int     `json:"threshold"`
	Percent   float64 `json:"percent"`
	Metered   bool    `json:"metered"`
	Cwd       string  `json:"cwd"`
	ConfigDir string  `json:"config_dir"`
	Sessions  string  `json:"sessions"`
	Windows   []struct {
		Name    string  `json:"name"`
		Percent float64 `json:"percent"`
	} `json:"windows"`
}

type listing struct {
	Accounts []accountView `json:"accounts"`
	Default  *int          `json:"default"`
}

// list reads GET /v1/accounts.
func (s *server) list() listing {
	s.t.Helper()
	resp, raw := s.do("GET", "/v1/accounts", "")
	if resp.StatusCode != http.StatusOK {
		s.t.Fatalf("GET /v1/accounts: %d %s", resp.StatusCode, raw)
	}
	var l listing
	if err := json.Unmarshal(raw, &l); err != nil {
		s.t.Fatalf("GET /v1/accounts: %v\n%s", err, raw)
	}
	return l
}

// ids is the listing's account ids in the order they were sent.
func (l listing) ids() []int {
	out := make([]int, 0, len(l.Accounts))
	for _, a := range l.Accounts {
		out = append(out, a.ID)
	}
	return out
}

// runReply is a finished run as POST .../run answers it.
type runReply struct {
	Account   int    `json:"account"`
	Provider  string `json:"provider"`
	Model     string `json:"model"`
	Effort    string `json:"effort"`
	SessionID string `json:"session_id"`
	Result    string `json:"result"`
	IsError   bool   `json:"is_error"`
	ExitCode  int    `json:"exit_code"`
	Stderr    string `json:"stderr"`
	Error     string `json:"error"`
}

// run posts a body to an account's run endpoint, or to /v1/run for id 0.
func (s *server) run(id int, body string, hdr ...string) (int, runReply, []byte) {
	s.t.Helper()
	path := "/v1/run"
	if id != 0 {
		path = "/v1/accounts/" + strconv.Itoa(id) + "/run"
	}
	resp, raw := s.do("POST", path, body, hdr...)
	var out runReply
	_ = json.Unmarshal(raw, &out)
	return resp.StatusCode, out, raw
}

// frame is one Server-Sent Event: its name and its decoded data.
type frame struct {
	event string
	data  map[string]any
}

// sseFrames splits an event stream into frames, refusing any line that is
// not one of the two the server is meant to write.
func sseFrames(t *testing.T, body string) []frame {
	t.Helper()
	var out []frame
	for _, chunk := range strings.Split(strings.TrimSpace(body), "\n\n") {
		var f frame
		for _, line := range strings.Split(chunk, "\n") {
			switch {
			case strings.HasPrefix(line, "event: "):
				f.event = strings.TrimPrefix(line, "event: ")
			case strings.HasPrefix(line, "data: "):
				if err := json.Unmarshal([]byte(strings.TrimPrefix(line, "data: ")), &f.data); err != nil {
					t.Fatalf("data line is not JSON: %v\n%s", err, line)
				}
			default:
				t.Fatalf("unexpected SSE line %q in:\n%s", line, body)
			}
		}
		if f.event == "" || f.data == nil {
			t.Fatalf("frame without event or data:\n%s", chunk)
		}
		out = append(out, f)
	}
	return out
}

// lockedBuffer collects the server's stderr from exec's copying goroutine
// without racing the test that reads it back.
type lockedBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *lockedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *lockedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}
