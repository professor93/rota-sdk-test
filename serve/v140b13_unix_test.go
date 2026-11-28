//go:build unix

// These pin what rota 1.4.0-beta.13 added to the rota daemon's held
// sessions, from outside, over the daemon's own port: PATCH
// /v1/terminals/{id} — a stopped session resumed under its own id, a chat
// moved to another claude account after asking, a stopped session
// forgotten, and each refusal with the reason a program acts on — and what
// a held session says of itself: waiting_for in its description, and a state
// frame after its hello, sent again the moment it changes.
//
// The daemon is `rota serve start --foreground`, as a supervisor runs it,
// on a store of its own under a path that is not plain ASCII and short
// enough for its sockets, with the fake claude first on its PATH; each
// session is a holder process of its own, which it starts as this binary. A
// case's daemon is stopped, with every session it holds, by `rota serve stop
// --all --yes` when the case is done.

package serve_test

import (
	"bytes"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

// daemonHome is a store whose held sessions' sockets fit: a session's is
// <store>/terminals/<16 hex>/sock, which rota binds only within 100 bytes
// and a test's own temporary directory is usually too long for. The store is
// a directory of the system's temporary one named ö and a number, which is
// not plain ASCII, as storeDir's are, and is short: under macOS's own
// temporary directory a session's socket is 93 bytes at most. Where the
// temporary directory is longer than that leaves room for, the store is made
// under /tmp instead, so these cases do not skip for want of a few bytes.
// It goes with the test.
func daemonHome(t *testing.T) string {
	t.Helper()
	sock := ""
	for _, base := range []string{os.TempDir(), "/tmp"} {
		home, err := os.MkdirTemp(base, "ö")
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { os.RemoveAll(home) })
		if sock = filepath.Join(home, "terminals", strings.Repeat("0", 16), "sock"); len(sock) <= 100 {
			return home
		}
	}
	t.Skipf("a held session's socket, %s, is too long for a unix socket address here", sock)
	return ""
}

// startDaemon runs the rota daemon on a store of its own holding accounts
// (seed's when empty), with claude as the fake claude, a port on the
// loopback address taking the suite's token, and the terminal group on. It
// returns once the port answers, as a server the other helpers drive.
func startDaemon(t *testing.T, accounts, claude string) *server {
	t.Helper()
	onlyUnix(t)
	if buildErr != nil {
		t.Skip(buildErr)
	}
	home := daemonHome(t)
	if accounts == "" {
		accounts = seed()
	}
	if err := os.WriteFile(filepath.Join(home, "accounts.json"), []byte(accounts), 0o600); err != nil {
		t.Fatal(err)
	}
	bin := t.TempDir()
	for name, body := range map[string]string{"claude": claude, "grok": grokScript("")} {
		if err := os.WriteFile(filepath.Join(bin, name), []byte("#!/bin/sh\n"+body), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	addr := freeAddr(t)
	conf := filepath.Join(t.TempDir(), "server.toml")
	body := fmt.Sprintf("[server]\nlisten = %q\n\n[auth]\ntoken = %q\n\n[routes]\nterminal = true\n\n[runs]\nrefresh_every = \"0s\"\n", addr, token)
	if err := os.WriteFile(conf, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	// As start's server: the fakes and the shell's tools, a private HOME,
	// the store, and a proxy that lets nothing out.
	env := []string{"PATH=" + bin + ":/usr/bin:/bin", "HOME=" + t.TempDir(), "ROTA_HOME=" + home}
	if tmp := os.Getenv("TMPDIR"); tmp != "" {
		env = append(env, "TMPDIR="+tmp)
	}
	env = append(env, offline()...)

	s := &server{t: t, url: "http://" + addr, token: token, home: home, config: conf, stderr: &lockedBuffer{}}
	cmd := exec.Command(rotaBin, "serve", "start", "--foreground", "--config", conf)
	cmd.Env = env
	cmd.Stdout, cmd.Stderr = s.stderr, s.stderr
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	exited := make(chan struct{})
	go func() { _ = cmd.Wait(); close(exited) }()
	log := func() string {
		raw, _ := os.ReadFile(filepath.Join(home, "daemon.log"))
		return string(raw) + s.stderr.String()
	}
	// stopAll is `rota serve stop --all --yes`: with the daemon there, it asks
	// the daemon to end every session and then stop; with none, it hangs up
	// each holder itself.
	stopAll := func() error {
		stop := exec.Command(rotaBin, "serve", "stop", "--all", "--yes")
		stop.Env = env
		var out bytes.Buffer
		stop.Stdout, stop.Stderr = &out, &out
		stopped := make(chan error, 1)
		if err := stop.Start(); err != nil {
			stopped <- err
		} else {
			go func() { stopped <- stop.Wait() }()
		}
		select {
		case err := <-stopped:
			if err != nil {
				return fmt.Errorf("%v\n%s", err, out.String())
			}
			return nil
		case <-time.After(60 * time.Second):
			_ = stop.Process.Kill()
			return fmt.Errorf("it never finished\n%s", out.String())
		}
	}
	// Registered after every TempDir above, so the daemon and its sessions
	// are gone before their directories are.
	t.Cleanup(func() {
		failed := stopAll()
		if failed != nil {
			t.Errorf("rota serve stop --all: %v", failed)
		}
		select {
		case <-exited:
		case <-time.After(10 * time.Second):
			_ = cmd.Process.Signal(syscall.SIGKILL)
			<-exited
			t.Errorf("the daemon outlived rota serve stop --all:\n%s", log())
		}
		if failed != nil {
			// The daemon is gone now, so this one ends each session's
			// holder itself, and nothing the case started outlives it.
			if err := stopAll(); err != nil {
				t.Errorf("rota serve stop --all, with the daemon gone: %v", err)
			}
		}
	})
	for deadline := time.Now().Add(20 * time.Second); ; time.Sleep(50 * time.Millisecond) {
		select {
		case <-exited:
			t.Fatalf("the rota daemon exited before answering:\n%s", log())
		default:
		}
		req, _ := http.NewRequest("GET", s.url+"/v1/terminals", nil)
		req.Header.Set("Authorization", "Bearer "+token)
		if resp, err := client.Do(req); err == nil {
			resp.Body.Close()
			if resp.StatusCode == http.StatusOK {
				return s
			}
		}
		if time.Now().After(deadline) {
			t.Fatalf("the rota daemon never answered on %s:\n%s", addr, log())
		}
	}
}

// heldClaude is a claude at a terminal, as ttyClaude, that says first what it
// was started with, an argument to a line, and the name of its home, each
// short enough never to wrap on the screen a holder keeps. It keeps the file
// Claude Code keeps for a running session, <its home>/sessions/<pid>.json,
// as Claude Code's build for this system writes it: its pid, and its start
// as that build gives it — on Linux field 22 of /proc/<pid>/stat, clock
// ticks since boot; elsewhere what `ps -o lstart=` prints in UTC. "wait
// <what>" writes it waiting for that, "idle" waiting for nothing.
func heldClaude() string {
	return `j() { printf '%s' "$1" | sed 's/\\/\\\\/g; s/"/\\"/g'; }
registry() {
  : "${CLAUDE_CONFIG_DIR:?}"
  if [ -r /proc/$$/stat ]; then
    began=$(sed 's/.*) //' /proc/$$/stat | cut -d' ' -f20)
  else
    began=$(LC_ALL=C TZ=UTC ps -o lstart= -p $$ | sed 's/^ *//; s/ *$//')
  fi
  mkdir -p "$CLAUDE_CONFIG_DIR/sessions"
  f="$CLAUDE_CONFIG_DIR/sessions/$$.json"
  printf '{"pid":%s,"procStart":"%s","cwd":"%s","status":"%s","waitingFor":%s,"kind":"interactive","updatedAt":%s000}' \
    "$$" "$began" "$(j "$(pwd -P)")" "$1" "$2" "$(date +%s)" > "$f.tmp" && mv "$f.tmp" "$f"
}
for a in "$@"; do printf 'arg %s\r\n' "$a"; done
printf 'home %s\r\n' "${CLAUDE_CONFIG_DIR##*/}"
printf 'ready %s\r\n' "$(stty size)"
while IFS= read -r line; do
  case "$line" in
  bye) printf 'bye\r\n'; exit 0 ;;
  "wait "*) registry waiting "\"${line#wait }\""; printf 'now waiting\r\n' ;;
  idle) registry idle null; printf 'now idle\r\n' ;;
  *) printf 'got:%s\r\n' "$line" ;;
  esac
done
`
}

// describe is the daemon's description of one session.
func (s *server) describe(t *testing.T, id string) map[string]any {
	t.Helper()
	resp, raw := s.do("GET", "/v1/terminals/"+id, "")
	if resp.StatusCode != 200 {
		t.Fatalf("GET /v1/terminals/%s: %d %s", id, resp.StatusCode, raw)
	}
	return object(t, raw)
}

// listed is the session's row in GET /v1/terminals.
func (s *server) listed(t *testing.T, id string) map[string]any {
	t.Helper()
	for _, row := range s.terminals(t) {
		if row["id"] == id {
			return row
		}
	}
	t.Fatalf("GET /v1/terminals lists no %s", id)
	return nil
}

// stopHeld stops a held session and waits until it is described as stopped.
func (s *server) stopHeld(t *testing.T, id string) map[string]any {
	t.Helper()
	if resp, raw := s.do("DELETE", "/v1/terminals/"+id, ""); resp.StatusCode != 200 {
		t.Fatalf("DELETE /v1/terminals/%s: %d %s", id, resp.StatusCode, raw)
	}
	var last map[string]any
	for deadline := time.Now().Add(20 * time.Second); time.Now().Before(deadline); time.Sleep(50 * time.Millisecond) {
		last = s.describe(t, id)
		if st := last["state"]; st == "ended" || st == "interrupted" {
			return last
		}
	}
	t.Fatalf("session %s never stopped: %v", id, last)
	return nil
}

// patchStopped sends a change to a session that has just stopped. Its holder
// lets go of the session's directory a moment after the session is said to
// have stopped, and a change asked in that moment is refused as of a
// running one; this waits that moment out, for 20 seconds at most.
func (s *server) patchStopped(t *testing.T, id, body string) (int, map[string]any) {
	t.Helper()
	for deadline := time.Now().Add(20 * time.Second); ; time.Sleep(50 * time.Millisecond) {
		resp, raw := s.do("PATCH", "/v1/terminals/"+id, body)
		doc := object(t, raw)
		if resp.StatusCode != http.StatusConflict || doc["reason"] != "running" || time.Now().After(deadline) {
			return resp.StatusCode, doc
		}
	}
}

/* ------------------------------------------------------------ the cases --- */

// TestHeld_ARefusedChangeSaysItsReason: a change the daemon cannot make is
// answered with the error and, for a program to act on, a reason — an id
// nobody knows is 404; a resume or a forget of a session that is running is
// 409 running; a move to another kind of account is 409 provider, live or
// stopped; a resume of a session whose conversation rota never learned is
// 409 conversation; and a second session on a conversation one is on is 409
// conversation too.
func TestHeld_ARefusedChangeSaysItsReason(t *testing.T) {
	since(t, "1.4.0-beta.13")
	s := startDaemon(t, "", heldClaude())

	// Only a session forgotten between the ask and the start is 404 with
	// reason not_found; an id nobody knows has none.
	unknown := s.refused("PATCH", "/v1/terminals/0123456789abcdef", `{"resume":true}`)
	unknown.is(t, "an id nobody knows", http.StatusNotFound, "", "no terminal 0123456789abcdef")
	unknown.noReason(t, "an id nobody knows")

	on := s.startTerm(t, `{"account":2,"resume":"`+conv+`","label":"on"}`)
	id := on["id"].(string)
	s.endTerm(t, id)
	if on["held"] != true || on["conversation"] != conv {
		t.Fatalf("a session the daemon holds, on its conversation from the start: %v", on)
	}
	running := "session on is running; only a stopped session is resumed or forgotten"
	s.refused("PATCH", "/v1/terminals/"+id, `{"resume":true}`).is(t, "resume, running", http.StatusConflict, "running", running)
	s.refused("PATCH", "/v1/terminals/"+id, `{"forget":true}`).is(t, "forget, running", http.StatusConflict, "running", running)
	provider := "session on is a claude session and account 1 is a grok account; no CLI can read another's conversation"
	s.refused("PATCH", "/v1/terminals/"+id, `{"account":1}`).is(t, "a live move to grok", http.StatusConflict, "provider", provider)
	s.refused("POST", "/v1/terminals", `{"account":2,"resume":"`+conv+`"}`).
		is(t, "a second session on it", http.StatusConflict, "conversation", "session on is on conversation "+conv[:8])

	s.stopHeld(t, id)
	code, doc := s.patchStopped(t, id, `{"account":1}`)
	if code != http.StatusConflict || doc["reason"] != "provider" || doc["error"] != provider {
		t.Errorf("a stopped move to grok: %d %v", code, doc)
	}

	// A session started on no conversation, whose CLI never said which it
	// was in, has none to resume.
	plain := s.startTerm(t, `{"account":2,"label":"plain"}`)
	pid := plain["id"].(string)
	s.endTerm(t, pid)
	s.stopHeld(t, pid)
	code, doc = s.patchStopped(t, pid, `{"resume":true}`)
	if want := "rota never learned which conversation session plain was in; rota run 2 --resume <id> resumes one by its id"; code != http.StatusConflict ||
		doc["reason"] != "conversation" || doc["error"] != want {
		t.Errorf("a resume of a session on no known conversation: %d %v", code, doc)
	}
	if d := s.describe(t, pid); d["resumable"] != false {
		t.Errorf("and it is not said to be resumable: %v", d)
	}
}

// TestHeld_AStoppedSessionResumesUnderItsOwnID: a claude session that has
// stopped, on a conversation rota knows, is resumable, and a resume starts
// it again under the same id on that conversation, its CLI handed --resume
// and the id, at the size asked for, the same name, its output going on from
// where it had got to.
func TestHeld_AStoppedSessionResumesUnderItsOwnID(t *testing.T) {
	since(t, "1.4.0-beta.13")
	s := startDaemon(t, "", heldClaude())
	id := s.startTerm(t, `{"account":2,"resume":"`+conv+`","label":"again","cols":100,"rows":30}`)["id"].(string)
	s.endTerm(t, id)
	tm := s.attachTerm(t, id, s.token, "")
	tm.waitOut("ready 30 100")
	stopped := s.stopHeld(t, id)
	if stopped["resumable"] != true || stopped["status"] != "stopped" {
		t.Fatalf("an ended claude session on a known conversation is resumable: %v", stopped)
	}
	offset, _ := s.listed(t, id)["offset"].(float64)

	code, doc := s.patchStopped(t, id, `{"resume":true,"cols":90,"rows":20}`)
	if code != http.StatusOK || doc["id"] != id || doc["conversation"] != conv || doc["name"] != "again" {
		t.Fatalf("a resume answers the session's description, under its own id: %d %v", code, doc)
	}
	tm = s.attachTerm(t, id, s.token, "")
	hello := tm.waitType("hello")
	if at, _ := hello["offset"].(float64); at < offset {
		t.Fatalf("its output goes on from %v, where it had got to, and the hello says %v", offset, hello["offset"])
	}
	tm.waitOut("ready 20 90")
	onConversation(t, tm.out.String(), "ready 30 100", "ready 20 90")
	if d := s.describe(t, id); d["state"] != "live" || d["ended"] == true {
		t.Fatalf("it is live again: %v", d)
	}
}

// TestHeld_AForgottenSessionIsGone: forget takes a stopped session's record
// away — answered {"ok":true}, and nothing lists or describes it after — and
// is refused while it runs.
func TestHeld_AForgottenSessionIsGone(t *testing.T) {
	since(t, "1.4.0-beta.13")
	s := startDaemon(t, "", heldClaude())
	id := s.startTerm(t, `{"account":2,"label":"gone"}`)["id"].(string)
	s.endTerm(t, id)
	s.stopHeld(t, id)

	code, doc := s.patchStopped(t, id, `{"forget":true}`)
	if code != http.StatusOK || doc["ok"] != true || len(doc) != 1 {
		t.Fatalf("a forget answers {\"ok\":true}: %d %v", code, doc)
	}
	if resp, raw := s.do("GET", "/v1/terminals/"+id, ""); resp.StatusCode != http.StatusNotFound {
		t.Fatalf("a forgotten session is described still: %d %s", resp.StatusCode, raw)
	}
	_, raw := s.do("GET", "/v1/terminals", "")
	if strings.Contains(string(raw), id) {
		t.Fatalf("a forgotten session is listed still: %s", raw)
	}
	if _, err := os.Stat(filepath.Join(s.home, "terminals", id)); !os.IsNotExist(err) {
		t.Fatalf("its record is still in the store: %v", err)
	}
	s.refused("PATCH", "/v1/terminals/"+id, `{"forget":true}`).
		is(t, "forgotten twice", http.StatusNotFound, "", "no terminal "+id)
}

// TestHeld_ASessionSaysWhatItWaitsForTheMomentItDoes: a held session's
// description carries waiting_for, what its CLI's own registry says it waits
// on its person for, "" while it waits for nothing and once it has stopped;
// and its socket sends each viewer a state frame after the hello and before
// any output, and everyone attached a new one as soon as that changes.
func TestHeld_ASessionSaysWhatItWaitsForTheMomentItDoes(t *testing.T) {
	since(t, "1.4.0-beta.13")
	s := startDaemon(t, "", heldClaude())
	id := s.startTerm(t, `{"account":2,"label":"asks"}`)["id"].(string)
	s.endTerm(t, id)
	if row := s.listed(t, id); row["waiting_for"] != "" || row["status"] == "needs_you" {
		t.Fatalf("a session waiting for nothing is listed %v %v", row["waiting_for"], row["status"])
	}

	tm := s.attachTerm(t, id, s.token, "")
	tm.waitType("hello")
	// The very next frames: a keyboard document may come first, output may
	// not.
	var state map[string]any
	for state == nil {
		op, payload := tm.step()
		switch op {
		case opBinary:
			t.Fatalf("output arrived before the state frame: %q", payload)
		case opText:
			if doc := tm.c.log[len(tm.c.log)-1]; doc["type"] == "state" {
				state = doc
			}
		case opClose:
			t.Fatalf("the socket closed before a state frame:\n%s", tm.c.all())
		}
	}
	tm.seen = len(tm.c.log)
	for _, k := range []string{"status", "waiting_for", "title", "name"} {
		if _, ok := state[k]; !ok {
			t.Fatalf("the state frame has no %s: %v", k, state)
		}
	}
	if state["waiting_for"] != "" || state["name"] != "asks" || state["status"] == "needs_you" {
		t.Fatalf("the state frame says %v", state)
	}
	tm.waitOut("ready ")

	tm.typeIn("wait permission\n")
	tm.waitOut("now waiting")
	asked := tm.waitDoc("a state frame waiting for permission", func(doc map[string]any) bool {
		return doc["type"] == "state" && doc["waiting_for"] == "permission"
	})
	if asked["status"] != "needs_you" {
		t.Fatalf("a session waiting on its person needs it: %v", asked)
	}
	if row := s.listed(t, id); row["waiting_for"] != "permission" || row["status"] != "needs_you" {
		t.Fatalf("and the listing says the same: %v %v", row["waiting_for"], row["status"])
	}

	tm.typeIn("idle\n")
	tm.waitOut("now idle")
	back := tm.waitDoc("a state frame waiting for nothing", func(doc map[string]any) bool {
		return doc["type"] == "state" && doc["waiting_for"] == ""
	})
	if back["status"] == "needs_you" {
		t.Fatalf("a session waiting for nothing does not need its person: %v", back)
	}

	tm.typeIn("wait permission\n")
	tm.waitDoc("a state frame waiting again", func(doc map[string]any) bool {
		return doc["type"] == "state" && doc["waiting_for"] == "permission"
	})
	if stopped := s.stopHeld(t, id); stopped["waiting_for"] != "" || stopped["status"] != "stopped" {
		t.Fatalf("a session that has stopped waits for nothing: %v %v", stopped["waiting_for"], stopped["status"])
	}
}

/* ----------------------------------------------------- moving a chat --- */

// moveStore is a store with a grok account and four claude accounts that
// keep their conversations to themselves: 2 and 3 in one organization, 4 in
// another, and 5 in one nobody knows.
func moveStore() string {
	now := time.Now().UnixMilli()
	claude := func(id int, org string) string {
		o := ""
		if org != "" {
			o = fmt.Sprintf(`"org":%q,`, org)
		}
		return fmt.Sprintf(`{"id":%d,"provider":"claude","email":"%s@x","order":%d,"sessions":"own",%s"quotaAt":%d,
  "quota":{"windows":[{"name":"five_hour","percent":10,"primary":true}]},
  "token":{"accessToken":"tok-%d","expiresAt":0}}`, id, []string{"", "", "two", "three", "four", "five"}[id], id, o, now, id)
	}
	return `{"ordered":true,"accounts":[
 {"id":1,"provider":"grok","email":"g@x","order":1,"token":{"accessToken":"xai-fake"}},
 ` + claude(2, "o-1") + `,
 ` + claude(3, "o-1") + `,
 ` + claude(4, "o-2") + `,
 ` + claude(5, "") + `]}`
}

// TestHeld_AMoveThatCostsSomethingIsAskedFirst: a live session's move costs
// whatever its CLI is doing in this turn, and a move to an account in
// another organization, or one rota cannot place, may cost Claude's earlier
// thinking. Asked without confirm, it is 409 confirm, in one sentence a
// person can be asked, with the costs as warnings, and nothing changes;
// asked again with confirm, the session moves in place: the same id, its
// viewers told with a moved frame, and its CLI started again on the target
// on the same conversation.
func TestHeld_AMoveThatCostsSomethingIsAskedFirst(t *testing.T) {
	since(t, "1.4.0-beta.13")
	s := startDaemon(t, moveStore(), heldClaude())
	id := s.startTerm(t, `{"account":2,"resume":"`+conv+`","label":"mv"}`)["id"].(string)
	s.endTerm(t, id)
	tm := s.attachTerm(t, id, s.token, "")
	tm.waitOut("ready ")

	turn := "Its CLI is stopped and starts again there on the same conversation; whatever it is doing in this turn is lost."
	for _, c := range []struct {
		to       int
		costs    string
		sentence string
	}{
		{3, "[turn]", "Move mv to #3 three@x? " + turn},
		{4, "[turn organization]", "Move mv to #4 four@x? " + turn + " #4 four@x is in another organization: Claude Code keeps"},
		{5, "[turn organization_unknown]", "Move mv to #5 five@x? " + turn + " rota cannot tell whether #5 five@x is in the same organization: Claude Code keeps"},
	} {
		resp, raw := s.do("PATCH", "/v1/terminals/"+id, fmt.Sprintf(`{"account":%d}`, c.to))
		doc := object(t, raw)
		msg, _ := doc["error"].(string)
		if resp.StatusCode != http.StatusConflict || doc["reason"] != "confirm" || fmt.Sprint(doc["warnings"]) != c.costs ||
			!strings.HasPrefix(msg, c.sentence) {
			t.Errorf("a move to %d asked without confirm: %d %s, want 409 confirm %s saying %q", c.to, resp.StatusCode, raw, c.costs, c.sentence)
		}
	}
	if d := s.describe(t, id); d["state"] != "live" || d["account"].(map[string]any)["id"] != float64(2) {
		t.Fatalf("nothing changed: %v", d)
	}

	resp, raw := s.do("PATCH", "/v1/terminals/"+id, `{"account":3,"confirm":true}`)
	doc := object(t, raw)
	if resp.StatusCode != http.StatusOK || doc["id"] != id || doc["account"].(map[string]any)["id"] != float64(3) {
		t.Fatalf("a confirmed move answers the session, under its own id, on the target: %d %s", resp.StatusCode, raw)
	}
	moved := tm.waitType("moved")
	if acc, _ := moved["account"].(map[string]any); acc["id"] != float64(3) || acc["provider"] != "claude" {
		t.Fatalf("the moved frame names the target: %v", moved)
	}
	tm.waitOut("home claude-3")
	onConversation(t, tm.out.String(), "home claude-2", "home claude-3")
}

// TestHeld_AStoppedSessionMovesWithItsConversation: a stopped session moved
// to another claude account in the same organization costs nothing, so it
// is made at once: started there under its own id, on its conversation,
// whose transcript is brought to the target's home first.
func TestHeld_AStoppedSessionMovesWithItsConversation(t *testing.T) {
	since(t, "1.4.0-beta.13")
	s := startDaemon(t, moveStore(), heldClaude())
	body := `{"type":"user","sessionId":"` + conv + `","message":{"content":"said on two"}}` + "\n"
	from := filepath.Join(s.home, "homes", "claude-2", "projects", "-tmp-x", conv+".jsonl")
	if err := os.MkdirAll(filepath.Dir(from), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(from, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	id := s.startTerm(t, `{"account":2,"resume":"`+conv+`","label":"mv"}`)["id"].(string)
	s.endTerm(t, id)
	s.stopHeld(t, id)

	code, doc := s.patchStopped(t, id, `{"account":3}`)
	if code != http.StatusOK || doc["id"] != id || doc["conversation"] != conv || doc["account"].(map[string]any)["id"] != float64(3) {
		t.Fatalf("a stopped move within one organization is made at once: %d %v", code, doc)
	}
	to := filepath.Join(s.home, "homes", "claude-3", "projects", "-tmp-x", conv+".jsonl")
	if got, err := os.ReadFile(to); err != nil || string(got) != body {
		t.Fatalf("the transcript is brought to the target's home: %q %v", got, err)
	}
	tm := s.attachTerm(t, id, s.token, "")
	tm.waitOut("home claude-3")
	onConversation(t, tm.out.String(), "home claude-2", "home claude-3")
}

// onConversation fails unless the life of a session that printed now, after
// the one that printed before if that is shown too, was handed --resume and
// the conversation.
func onConversation(t *testing.T, out, before, now string) {
	t.Helper()
	life := out[:strings.LastIndex(out, now)]
	if i := strings.LastIndex(life, before); i >= 0 {
		life = life[i+len(before):]
	}
	if !strings.Contains(life, "arg --resume") || !strings.Contains(life, "arg "+conv) {
		t.Fatalf("the CLI that printed %q was not started on the conversation; it said:\n%s", now, life)
	}
}
