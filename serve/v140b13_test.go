// These pin what rota 1.4.0-beta.13 added to the terminal group that a
// server running its terminals itself shows from outside: PATCH
// /v1/terminals/{id}, which only the rota daemon acts on and every other
// server refuses with a reason a program reads; resume on POST
// /v1/terminals, with its refusals and the one conversation a terminal is
// on; that only a held session has a state frame; and the terminal page's
// files, asked for under a digest of what is embedded, kept for a year only
// under it. The daemon's side is v140b13_unix_test.go.
//
// Nothing here names anything the pinned module lacks, and each case skips
// on a binary older than 1.4.0-beta.13.

package serve_test

import (
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"
)

// conv is a Claude Code conversation's id, as Claude Code writes one: a
// UUID in lower case.
const conv = "01a00000-0000-7000-8000-00000000b13a"

// refusal is an error answer with the reason a program acts on.
type refusal struct {
	code   int
	error  string
	reason string
	raw    string
}

// noReason fails when the refusal carries a reason.
func (r refusal) noReason(t *testing.T, what string) {
	t.Helper()
	if r.reason != "" {
		t.Errorf("%s carries reason %q: %s", what, r.reason, r.raw)
	}
}

func (s *server) refused(method, path, body string) refusal {
	s.t.Helper()
	resp, raw := s.do(method, path, body)
	doc := object(s.t, raw)
	r := refusal{code: resp.StatusCode, raw: string(raw)}
	r.error, _ = doc["error"].(string)
	r.reason, _ = doc["reason"].(string)
	return r
}

// is fails unless the answer is code with the sentence and, where reason is
// not "", that reason. A refusal that must carry no reason says so with
// noReason.
func (r refusal) is(t *testing.T, what string, code int, reason, sentence string) {
	t.Helper()
	if r.code != code || reason != "" && r.reason != reason || !strings.Contains(r.error, sentence) {
		t.Errorf("%s: %d %s, want %d reason %q saying %q", what, r.code, r.raw, code, reason, sentence)
	}
}

/* ------------------------------------------- PATCH /v1/terminals/{id} --- */

// TestPatchTerminal_AServerThatRunsItsTerminalsHoldsNoneToChange: resuming,
// moving and forgetting are the rota daemon's, which holds its sessions in
// processes of their own. A server that runs its terminals itself reads the
// body as strictly as the daemon does, refuses what only the control socket
// gives, and then says, 409 not_held, that it has nothing to change.
func TestPatchTerminal_AServerThatRunsItsTerminalsHoldsNoneToChange(t *testing.T) {
	since(t, "1.4.0-beta.13")
	onlyUnix(t)
	s := start(t, opts{config: terminalConfig(), claude: ttyClaude()})
	id := s.startTerm(t, `{"account":2}`)["id"].(string)
	s.endTerm(t, id)

	path := "/v1/terminals/" + id
	for _, c := range []struct{ body, sentence string }{
		{`{}`, "a change to a terminal is one of resume, account or forget"},
		{`{"resume":true,"forget":true}`, "a change to a terminal is one of resume, account or forget"},
		{`{"resume":true,"account":2}`, "a change to a terminal is one of resume, account or forget"},
		{`{"resume":true,"confirm":true}`, "confirm goes with account"},
		{`{"forget":true,"cols":80}`, "forget takes nothing else"},
	} {
		s.refused("PATCH", path, c.body).is(t, c.body, http.StatusBadRequest, "", c.sentence)
	}
	if r := s.refused("PATCH", path, `{"resume":true,"later":1}`); r.code != http.StatusBadRequest {
		t.Errorf("a key it does not know: %d %s", r.code, r.raw)
	}
	s.refused("PATCH", path, `{"resume":true,"env":["PATH=/bin"]}`).
		is(t, "env over TCP", http.StatusForbidden, "", "env is taken only over the control socket")

	notHeld := "this server runs its terminals itself, so it holds no session to resume, move or forget; the rota daemon does that"
	for _, body := range []string{`{"resume":true}`, `{"account":2}`, `{"forget":true}`} {
		s.refused("PATCH", path, body).is(t, body, http.StatusConflict, "not_held", notHeld)
	}
	// And the terminal goes on as it was.
	if got := s.terminals(t)[0]; got["id"] != id || got["ended"] != false {
		t.Fatalf("the terminal changed: %v", got)
	}
}

/* ------------------------------------------ resume on POST /v1/terminals --- */

// TestPostTerminal_ResumeIsRefusedWhatCannotResumeIt: resume is a Claude
// Code conversation by its id, which a shell has none of, another provider's
// CLI cannot read, and arguments that pick a conversation themselves would
// contradict; arguments that name two conversations cannot be claimed as
// one. Each is refused before anything starts, saying why.
func TestPostTerminal_ResumeIsRefusedWhatCannotResumeIt(t *testing.T) {
	since(t, "1.4.0-beta.13")
	onlyUnix(t)
	s := start(t, opts{config: terminalConfig(), claude: ttyClaude()})
	other := "01a00000-0000-7000-8000-00000000b13b"
	for _, c := range []struct{ body, sentence string }{
		{`{"kind":"shell","resume":"` + conv + `"}`, "a shell has no conversation to resume"},
		{`{"account":2,"resume":"not an id"}`, `resume is a Claude Code session id, and "not an id" is not one`},
		{`{"account":2,"resume":"` + conv + `","args":["--continue"]}`, "resume picks the conversation; its arguments may not pick another (--continue)"},
		{`{"account":2,"resume":"` + conv + `","args":["--session-id","` + other + `"]}`, "resume picks the conversation; its arguments may not pick another (--session-id)"},
		{`{"account":1,"resume":"` + conv + `"}`, "resume names a Claude Code conversation; a grok account resumes with its own CLI's arguments"},
		{`{"account":2,"args":["--resume","` + conv + `","--session-id","` + other + `"]}`, "the arguments name two conversations, " + conv[:8] + " and " + other[:8] + "; give one"},
	} {
		s.refused("POST", "/v1/terminals", c.body).is(t, c.body, http.StatusBadRequest, "", c.sentence)
	}
	if resp, raw := s.do("GET", "/v1/terminals", ""); resp.StatusCode != 200 || strings.Contains(string(raw), `"id"`) {
		t.Fatalf("nothing was started: %d %s", resp.StatusCode, raw)
	}
}

// TestPostTerminal_AConversationRunsInOneTerminalAtATime: two CLIs on one
// transcript would fork it, so while a terminal is on a conversation —
// started with resume, or with claude arguments that name it by its id — a
// second one on it is refused, 409 conversation, naming the first; one on
// another conversation is not.
func TestPostTerminal_AConversationRunsInOneTerminalAtATime(t *testing.T) {
	since(t, "1.4.0-beta.13")
	onlyUnix(t)
	s := start(t, opts{config: terminalConfig(), claude: ttyClaude()})
	first := s.startTerm(t, `{"account":2,"resume":"`+conv+`","label":"first"}`)
	s.endTerm(t, first["id"].(string))

	on := "session first is on conversation " + conv[:8]
	for _, body := range []string{
		`{"account":2,"resume":"` + conv + `"}`,
		// The id taken in any case is the one conversation.
		`{"account":2,"resume":"` + strings.ToUpper(conv) + `"}`,
		`{"account":2,"args":["--resume","` + conv + `"]}`,
		`{"account":2,"args":["--session-id","` + conv + `"]}`,
	} {
		s.refused("POST", "/v1/terminals", body).is(t, body, http.StatusConflict, "conversation", on)
	}
	if n := len(s.terminals(t)); n != 1 {
		t.Fatalf("one terminal, not %d", n)
	}

	// Once it has ended, the conversation is free again.
	s.do("DELETE", "/v1/terminals/"+first["id"].(string), "")
	waitEnded(t, s, first["id"].(string))
	again := startFreed(t, s, `{"account":2,"resume":"`+conv+`"}`)
	s.endTerm(t, again["id"].(string))
}

// startFreed starts a terminal on a conversation another terminal was on
// until it ended. The listing says a terminal has ended a moment before it
// lets go of its account and its conversation, so a start in that moment is
// refused, 409 conversation, as if it still ran; this waits that moment out,
// for 15 seconds at most, and takes any other answer as the answer.
func startFreed(t *testing.T, s *server, body string) map[string]any {
	t.Helper()
	for deadline := time.Now().Add(15 * time.Second); ; time.Sleep(20 * time.Millisecond) {
		resp, raw := s.do("POST", "/v1/terminals", body)
		if resp.StatusCode == http.StatusCreated {
			return object(t, raw)
		}
		if resp.StatusCode != http.StatusConflict || object(t, raw)["reason"] != "conversation" || time.Now().After(deadline) {
			t.Fatalf("the conversation is free once its terminal has ended: %d %s", resp.StatusCode, raw)
		}
	}
}

// TestPostTerminal_ResumeGoesToTheAccountThatHoldsTheConversation: with no
// account named, a conversation is resumed on the claude account whose own
// home holds it, not the rotation's first; named, the account is the one
// named, and the transcript is brought to its home first, so its CLI finds
// it where it would have written it. Either way the CLI is handed --resume
// and the id.
func TestPostTerminal_ResumeGoesToTheAccountThatHoldsTheConversation(t *testing.T) {
	since(t, "1.4.0-beta.13")
	onlyUnix(t)
	now := time.Now()
	accounts := fmt.Sprintf(`{"ordered":true,"accounts":[
 {"id":2,"provider":"claude","email":"c@x","order":1,"sessions":"own","quotaAt":%[1]d,
  "quota":{"windows":[{"name":"five_hour","percent":10,"primary":true}]},
  "token":{"accessToken":"tok-2","expiresAt":0}},
 {"id":3,"provider":"claude","email":"d@x","order":2,"sessions":"own","quotaAt":%[1]d,
  "quota":{"windows":[{"name":"five_hour","percent":10,"primary":true}]},
  "token":{"accessToken":"tok-3","expiresAt":0}}]}`, now.UnixMilli())
	s := start(t, opts{config: terminalConfig(), claude: argsClaude(), accounts: accounts})
	body := `{"type":"user","sessionId":"` + conv + `","message":{"content":"said on 3"}}` + "\n"
	held := filepath.Join(s.home, "homes", "claude-3", "projects", "-tmp-x", conv+".jsonl")
	if err := os.MkdirAll(filepath.Dir(held), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(held, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}

	doc := s.startTerm(t, `{"resume":"`+conv+`"}`)
	id := doc["id"].(string)
	s.endTerm(t, id)
	if acc, _ := doc["account"].(map[string]any); acc["id"] != float64(3) {
		t.Fatalf("the conversation is in account 3's home, and it went to %v", doc["account"])
	}
	tm := s.attachTerm(t, id, s.token, "")
	tm.waitOut("--resume " + conv)
	s.do("DELETE", "/v1/terminals/"+id, "")
	waitEnded(t, s, id)

	doc = startFreed(t, s, `{"account":2,"resume":"`+conv+`"}`)
	s.endTerm(t, doc["id"].(string))
	if acc, _ := doc["account"].(map[string]any); acc["id"] != float64(2) {
		t.Fatalf("named, the account is the one named: %v", doc["account"])
	}
	brought := filepath.Join(s.home, "homes", "claude-2", "projects", "-tmp-x", conv+".jsonl")
	if got, err := os.ReadFile(brought); err != nil || string(got) != body {
		t.Fatalf("the transcript is brought to account 2's home: %q %v", got, err)
	}
	if got, _ := os.ReadFile(held); string(got) != body {
		t.Fatalf("and account 3's stays as it was: %q", got)
	}
}

// argsClaude is ttyClaude saying first what it was started with.
func argsClaude() string {
	return "printf 'args %s\\r\\n' \"$*\"\n" + ttyClaude()
}

// waitEnded waits for the listing to say a terminal has ended.
func waitEnded(t *testing.T, s *server, id string) map[string]any {
	t.Helper()
	var last map[string]any
	for deadline := time.Now().Add(15 * time.Second); time.Now().Before(deadline); time.Sleep(50 * time.Millisecond) {
		resp, raw := s.do("GET", "/v1/terminals/"+id, "")
		if resp.StatusCode != 200 {
			t.Fatalf("GET /v1/terminals/%s: %d %s", id, resp.StatusCode, raw)
		}
		last = object(t, raw)
		if last["ended"] == true {
			return last
		}
	}
	t.Fatalf("terminal %s never ended: %v", id, last)
	return nil
}

/* ------------------------------------------------------ the state frame --- */

// TestTerminalSocket_ATerminalThatIsNotHeldSendsNoState: the state frame is
// a held session's, read from its CLI's own registry; a terminal a server
// runs itself sends none, after its hello or ever.
func TestTerminalSocket_ATerminalThatIsNotHeldSendsNoState(t *testing.T) {
	since(t, "1.4.0-beta.13")
	onlyUnix(t)
	s := start(t, opts{config: terminalConfig(), claude: ttyClaude()})
	id := s.startTerm(t, `{"account":2}`)["id"].(string)
	s.endTerm(t, id)
	tm := s.attachTerm(t, id, s.token, "")
	tm.waitType("hello")
	tm.waitOut("ready ")
	tm.typeIn("hello\n")
	tm.waitOut("got:hello")
	for _, doc := range tm.c.log {
		if doc["type"] == "state" {
			t.Fatalf("a terminal that is not held sent %v", doc)
		}
	}
}

/* ------------------------------------------------- the pages' own files --- */

// assetRef is a file a page asks for: its path and the v it asks under.
var assetRef = regexp.MustCompile(`(?:href|src)="(/assets/[^"?]+)\?v=([^"]*)"`)

// pageAssets is every file a page asks for under the assets' digest, by
// path, and the one v they are all asked under; it fails when they are asked
// under more than one. The emulator's files, under /assets/xterm/, are asked
// for under the version instead, and are left out.
func pageAssets(t *testing.T, s *server, page string) ([]string, string) {
	t.Helper()
	resp, raw := s.do("GET", page, "")
	if resp.StatusCode != 200 {
		t.Fatalf("GET %s: %d", page, resp.StatusCode)
	}
	var paths []string
	v := ""
	for _, m := range assetRef.FindAllStringSubmatch(string(raw), -1) {
		if strings.HasPrefix(m[1], "/assets/xterm/") {
			continue
		}
		paths = append(paths, m[1])
		if v != "" && m[2] != v {
			t.Fatalf("%s asks for its files under %q and %q", page, v, m[2])
		}
		v = m[2]
	}
	if len(paths) == 0 {
		t.Fatalf("%s asks for no file under ?v=:\n%s", page, raw)
	}
	return paths, v
}

// cacheOf is the Cache-Control a file is answered with.
func cacheOf(t *testing.T, s *server, path string) string {
	t.Helper()
	resp, raw := s.do("GET", path, "")
	if resp.StatusCode != 200 || len(raw) == 0 {
		t.Fatalf("GET %s: %d, %d bytes", path, resp.StatusCode, len(raw))
	}
	return resp.Header.Get("Cache-Control")
}

const kept = "public, max-age=31536000, immutable"

// TestAssets_ThePagesAskUnderADigestAndOnlyThatIsKept: both pages ask for
// page.css, page.js and the terminal page's own files under /assets/term/
// under one digest of what is embedded — not the version, which two builds of
// one beta share — and only that URL may be kept for a year; the same file
// under any other query, or none, is answered no-cache, so a browser never
// runs an upgraded rota with an old script. The emulator keeps its version
// query. The terminal page's script is all in those files: it has none
// inline, and its policy admits none.
func TestAssets_ThePagesAskUnderADigestAndOnlyThatIsKept(t *testing.T) {
	since(t, "1.4.0-beta.13")
	s := start(t, opts{config: terminalConfig()})

	paths, digest := pageAssets(t, s, "/terminal")
	if digest == "" || digest == binVersion {
		t.Fatalf("the files are asked for under %q, want a digest of what is embedded, not the version", digest)
	}
	for _, want := range []string{"/assets/page.css", "/assets/page.js"} {
		if !contains(paths, want) {
			t.Errorf("the terminal page does not ask for %s: %v", want, paths)
		}
	}
	term := ""
	for _, p := range paths {
		if strings.HasPrefix(p, "/assets/term/") {
			term = p
			break
		}
	}
	if term == "" {
		t.Fatalf("the terminal page asks for none of its own files under /assets/term/: %v", paths)
	}
	for _, p := range paths {
		if got := cacheOf(t, s, p+"?v="+digest); got != kept {
			t.Errorf("%s under the digest is %q, want %q", p, got, kept)
		}
		for _, q := range []string{"", "?v=" + binVersion, "?v=0000000000000000", "?x=" + digest} {
			if got := cacheOf(t, s, p+q); got != "no-cache" {
				t.Errorf("%s%s is %q, want no-cache", p, q, got)
			}
		}
	}

	// The playground asks for the files the two pages share under the same.
	shared, v := pageAssets(t, s, "/playground")
	if v != digest || !contains(shared, "/assets/page.js") || !contains(shared, "/assets/page.css") {
		t.Errorf("the playground asks for %v under %q, want page.css and page.js under %q", shared, v, digest)
	}

	// The emulator is pinned by its sums, and asked for under the version.
	for _, p := range []string{"/assets/xterm/xterm.js", "/assets/xterm/addon-unicode11.js"} {
		if got := cacheOf(t, s, p+"?v="+binVersion); got != kept {
			t.Errorf("%s under the version is %q, want %q", p, got, kept)
		}
		if got := cacheOf(t, s, p+"?v="+digest); got != "no-cache" {
			t.Errorf("%s under the digest is %q, want no-cache", p, got)
		}
	}

	resp, raw := s.do("GET", "/terminal", "")
	csp, script := resp.Header.Get("Content-Security-Policy"), ""
	for _, d := range strings.Split(csp, ";") {
		if d = strings.TrimSpace(d); strings.HasPrefix(d, "script-src ") {
			script = d
		}
	}
	if script != "script-src 'self'" {
		t.Errorf("the terminal page's scripts are %q, want script-src 'self' alone: %q", script, csp)
	}
	for _, tag := range regexp.MustCompile(`<script[^>]*>`).FindAllString(string(raw), -1) {
		if !strings.Contains(tag, ` src="`) {
			t.Errorf("the terminal page runs a script inline: %s", tag)
		}
	}

	// The terminal page's own files go where the page goes.
	off := start(t, opts{})
	if resp, _ := off.do("GET", term+"?v="+digest, ""); resp.StatusCode != 404 {
		t.Errorf("%s with no terminal page answered %d, want 404", term, resp.StatusCode)
	}
	if got := cacheOf(t, off, "/assets/page.js?v="+digest); got != kept {
		t.Errorf("the playground's page.js under the digest is %q, want %q", got, kept)
	}
}

func contains(list []string, s string) bool {
	for _, x := range list {
		if x == s {
			return true
		}
	}
	return false
}
