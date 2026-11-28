// These pin sessions.CopyForResume as an SDK caller sees it from
// 1.4.0-beta.13, over files alone: a store of two claude accounts that keep
// their conversations to themselves, and the transcripts and folders a test
// writes into their homes. Its signature is the one every published module
// has, so this package builds against any of them; what it pins is what
// 1.4.0-beta.13 made of it, and each case skips on a module older than that.
//
//   - A newer copy that goes on from the target's own is appended to the
//     target's file, which stays the same file; an older or equal one, or a
//     copy that forked, leaves the target's alone, and a fork is told to the
//     store's Warn. A target cut short part-way through a record is finished
//     from a copy that goes on from it. A log is brought to its last complete
//     line, never half a record.
//   - The folder Claude Code keeps beside a transcript, named for the
//     conversation, comes with it: the files the target lacks, from the copy
//     used, or, beside a transcript that is newest already, from a copy that
//     holds the same conversation or a start of it, never from a fork. A
//     link there is not followed. One resume brings at most 5,000 such
//     files, says how many it left, and a later resume brings them.
//
// Nothing here starts a CLI or reaches the network.

package handoff_test

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	rota "github.com/professor93/rota/lib"
	"github.com/professor93/rota/sessions"
	"github.com/professor93/rota/store"
	"rotatest/internal/release"
)

// TestMain gives every case a home and a Claude Code directory of its own,
// so that nothing here could read the person's, and leaves out what a rota
// that launched this one would have handed down.
func TestMain(m *testing.M) {
	home, err := os.MkdirTemp("", "rota-handoff-home")
	if err != nil {
		panic(err)
	}
	claude, err := os.MkdirTemp("", "rota-handoff-claude")
	if err != nil {
		panic(err)
	}
	for _, name := range []string{"ROTA_HOME", "ROTA_CLAUDE_HOME", "ROTA_ACCOUNT_ID", "ROTA_ACCOUNT", "ROTA_PROVIDER", "ROTA_TOKEN", "SSH_AUTH_SOCK"} {
		os.Unsetenv(name)
	}
	os.Setenv("HOME", home)
	os.Setenv("CLAUDE_CONFIG_DIR", claude)
	code := m.Run()
	os.RemoveAll(home)
	os.RemoveAll(claude)
	os.Exit(code)
}

// pair is two claude accounts, each keeping its conversations in its own
// home under the store.
const pair = `{"accounts":[
 {"id":1,"provider":"claude","uuid":"a1","email":"one@x","order":1,"sessions":"own"},
 {"id":2,"provider":"claude","uuid":"a2","email":"two@x","order":2,"sessions":"own"}],"nextId":3,"ordered":true}`

// fixture is a store holding pair, and every warning it was given.
type fixture struct {
	t      *testing.T
	st     *store.Store
	dir    string
	warned []string
}

func newFixture(t *testing.T) *fixture {
	t.Helper()
	release.Since(t, rota.Version, "1.4.0-beta.13")
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "accounts.json"), []byte(pair), 0o600); err != nil {
		t.Fatal(err)
	}
	st, err := store.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	f := &fixture{t: t, st: st, dir: dir}
	st.Warn = func(msg string) { f.warned = append(f.warned, msg) }
	return f
}

// transcript is where one conversation is in an account's home; side is
// the folder Claude Code keeps beside it.
func (f *fixture) transcript(account int, id string) string {
	return filepath.Join(f.dir, "homes", "claude-"+strconv.Itoa(account), "projects", "-tmp-x", id+".jsonl")
}

func (f *fixture) side(account int, id string) string {
	return strings.TrimSuffix(f.transcript(account, id), ".jsonl")
}

// resume copies the conversation to account 1, as a resume on it does.
func (f *fixture) resume(id string) {
	f.t.Helper()
	if err := sessions.CopyForResume(f.st, f.st.Find(1), id); err != nil {
		f.t.Fatalf("CopyForResume: %v", err)
	}
}

func (f *fixture) noWarning() {
	f.t.Helper()
	if len(f.warned) != 0 {
		f.t.Fatalf("the store was warned: %q", f.warned)
	}
}

// write puts body at path, the folders made on the way.
func write(t *testing.T, path, body string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
}

// lines is records, one to a line, each ended.
func lines(records ...string) string { return strings.Join(records, "\n") + "\n" }

func read(t *testing.T, path string) string {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(raw)
}

// at sets when path was last written, to the second, which every
// filesystem keeps exactly.
func at(t *testing.T, path string, when time.Time) {
	t.Helper()
	when = when.Truncate(time.Second)
	if err := os.Chtimes(path, when, when); err != nil {
		t.Fatal(err)
	}
}

func stat(t *testing.T, path string) os.FileInfo {
	t.Helper()
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	return info
}

// tree is every entry under root by its slash path, a folder's ending in a
// slash; none when there is no root.
func tree(t *testing.T, root string) []string {
	t.Helper()
	var got []string
	err := filepath.WalkDir(root, func(p string, d os.DirEntry, err error) error {
		if err != nil {
			if errors.Is(err, os.ErrNotExist) && p == root {
				return filepath.SkipDir
			}
			return err
		}
		if p == root {
			return nil
		}
		rel, _ := filepath.Rel(root, p)
		rel = filepath.ToSlash(rel)
		if d.IsDir() {
			rel += "/"
		}
		got = append(got, rel)
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	slices.Sort(got)
	return got
}

func sameTree(t *testing.T, root string, want ...string) {
	t.Helper()
	slices.Sort(want)
	if got := tree(t, root); !slices.Equal(got, want) {
		t.Fatalf("%s holds %q, want %q", root, got, want)
	}
}

// untouched fails unless path holds body and is the file before was, written
// when it was.
func untouched(t *testing.T, path string, before os.FileInfo, body string) {
	t.Helper()
	after := stat(t, path)
	if got := read(t, path); got != body {
		t.Fatalf("%s was written: %q, want %q", path, got, body)
	}
	if !os.SameFile(before, after) || !after.ModTime().Equal(before.ModTime()) {
		t.Fatalf("%s was replaced or touched", path)
	}
}

/* ------------------------------------------------- the newer copy wins --- */

// TestCopyForResume_ANewerCopyThatGoesOnIsAppendedInPlace: the target holds
// the conversation, and the other account's copy is newer and goes on from
// it. What that copy has more is appended to the target's own file, which
// stays the same file, so a CLI still writing to it loses nothing; a file
// beside it that the target lacks comes too, and one it has stays its own.
// Before 1.4.0-beta.13 this returned at once, leaving the older copy.
func TestCopyForResume_ANewerCopyThatGoesOnIsAppendedInPlace(t *testing.T) {
	f := newFixture(t)
	id := "01a00000-0000-7000-8000-00000000b001"
	mine, theirs := f.transcript(1, id), f.transcript(2, id)
	first, more := `{"type":"user","message":{"content":"on one"}}`, `{"type":"user","message":{"content":"on two"}}`
	write(t, mine, lines(first))
	write(t, theirs, lines(first, more))
	write(t, filepath.Join(f.side(2, id), "tool-results", "toolu_01.txt"), "two's output\n")
	write(t, filepath.Join(f.side(2, id), "tool-results", "same.txt"), "two's, different\n")
	write(t, filepath.Join(f.side(1, id), "tool-results", "same.txt"), "one's own\n")
	now := time.Now()
	at(t, mine, now.Add(-time.Hour))
	at(t, theirs, now)
	before := stat(t, mine)

	f.resume(id)
	if got := read(t, mine); got != lines(first, more) {
		t.Fatalf("the target holds %q, want what it had and what the newer copy has more", got)
	}
	if !os.SameFile(before, stat(t, mine)) {
		t.Fatal("the target's file was replaced, not added to")
	}
	if got := read(t, filepath.Join(f.side(1, id), "tool-results", "toolu_01.txt")); got != "two's output\n" {
		t.Fatalf("a file beside it the target lacked: %q", got)
	}
	if got := read(t, filepath.Join(f.side(1, id), "tool-results", "same.txt")); got != "one's own\n" {
		t.Fatalf("a file beside it the target has is its own: %q", got)
	}
	f.noWarning()
}

// TestCopyForResume_AnOlderOrEqualCopyLeavesTheTargetAlone: a copy that goes
// further but was written earlier, or one written at the same moment and no
// larger, is not newer, and the target's copy is left as it is.
func TestCopyForResume_AnOlderOrEqualCopyLeavesTheTargetAlone(t *testing.T) {
	for _, name := range []string{"older", "equal"} {
		t.Run(name, func(t *testing.T) {
			f := newFixture(t)
			id := "01a00000-0000-7000-8000-00000000b002"
			mine, theirs := f.transcript(1, id), f.transcript(2, id)
			first := `{"type":"user","message":{"content":"one"}}`
			write(t, mine, lines(first))
			now := time.Now()
			if name == "older" {
				write(t, theirs, lines(first, `{"type":"user","message":{"content":"two"}}`))
				at(t, theirs, now.Add(-2*time.Hour))
			} else {
				write(t, theirs, lines(first))
				at(t, theirs, now.Add(-time.Hour))
			}
			at(t, mine, now.Add(-time.Hour))
			before := stat(t, mine)

			f.resume(id)
			untouched(t, mine, before, lines(first))
			f.noWarning()
		})
	}
}

// TestCopyForResume_AForkIsLeftAloneAndTold: a newer copy that does not go
// on from the target's — the conversation taken on separately on the two
// accounts — writes nothing, brings nothing beside it, and the store's Warn
// is told once where the rest was said.
func TestCopyForResume_AForkIsLeftAloneAndTold(t *testing.T) {
	f := newFixture(t)
	id := "01a00000-0000-7000-8000-00000000b003"
	mine, theirs := f.transcript(1, id), f.transcript(2, id)
	base := `{"type":"user","message":{"content":"base"}}`
	write(t, mine, lines(base, `{"type":"user","message":{"content":"on one"}}`))
	write(t, theirs, lines(base, `{"type":"user","message":{"content":"on two instead, at more length"}}`))
	write(t, filepath.Join(f.side(2, id), "tool-results", "toolu_01.txt"), "on two\n")
	now := time.Now()
	at(t, mine, now.Add(-time.Hour))
	at(t, theirs, now)
	before, body := stat(t, mine), read(t, mine)

	f.resume(id)
	untouched(t, mine, before, body)
	if _, err := os.Lstat(f.side(1, id)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("nothing beside a fork may come: %v", err)
	}
	if len(f.warned) != 1 {
		t.Fatalf("a fork is told once: %q", f.warned)
	}
	for _, want := range []string{id[:8], "separate ways", f.st.Find(1).String(), f.st.Find(2).String()} {
		if !strings.Contains(f.warned[0], want) {
			t.Fatalf("the warning %q does not say %q", f.warned[0], want)
		}
	}
}

// TestCopyForResume_ATargetCutShortIsFinished: a target whose transcript ends
// part-way through a record, as only a copy cut short leaves it, is finished
// from a copy that goes on from it, even one written earlier.
func TestCopyForResume_ATargetCutShortIsFinished(t *testing.T) {
	f := newFixture(t)
	id := "01a00000-0000-7000-8000-00000000b004"
	mine, theirs := f.transcript(1, id), f.transcript(2, id)
	whole := lines(`{"type":"user","message":{"content":"one"}}`, `{"type":"user","message":{"content":"two"}}`)
	write(t, mine, whole[:len(whole)-12])
	write(t, theirs, whole)
	now := time.Now()
	at(t, mine, now)
	at(t, theirs, now.Add(-time.Hour))
	before := stat(t, mine)

	f.resume(id)
	if got := read(t, mine); got != whole {
		t.Fatalf("the target cut short holds %q, want %q", got, whole)
	}
	if !os.SameFile(before, stat(t, mine)) {
		t.Fatal("the target's file was replaced, not finished")
	}
}

// TestCopyForResume_OnlyCompleteRecordsAreBrought: a copy whose CLI is still
// writing its last record gives what it had finished, whether it is copied
// to a target that lacks it or appended to one that has a start of it.
func TestCopyForResume_OnlyCompleteRecordsAreBrought(t *testing.T) {
	for _, name := range []string{"copied", "appended"} {
		t.Run(name, func(t *testing.T) {
			f := newFixture(t)
			id := "01a00000-0000-7000-8000-00000000b005"
			mine, theirs := f.transcript(1, id), f.transcript(2, id)
			done := lines(`{"type":"user","message":{"content":"one"}}`, `{"type":"user","message":{"content":"two"}}`)
			write(t, theirs, done+`{"type":"assistant","message":{"cont`)
			if name == "appended" {
				write(t, mine, lines(`{"type":"user","message":{"content":"one"}}`))
				at(t, mine, time.Now().Add(-time.Hour))
			}

			f.resume(id)
			if got := read(t, mine); got != done {
				t.Fatalf("the target holds %q, want the complete records %q", got, done)
			}
		})
	}
}

/* --------------------------------------------- the folder beside it --- */

// TestCopyForResume_ACopiedTranscriptBringsTheFolderBesideIt: a transcript
// copied to an account that lacks it brings the folder beside it — the
// subagents' transcripts, however deep, a running one to its last complete
// line, and the tool output stored apart — at the same paths, files 0600 in
// 0700 folders; another conversation's folder stays where it is.
func TestCopyForResume_ACopiedTranscriptBringsTheFolderBesideIt(t *testing.T) {
	f := newFixture(t)
	id := "01a00000-0000-7000-8000-00000000b006"
	other := "01a00000-0000-7000-8000-00000000b0ff"
	write(t, f.transcript(2, id), lines(`{"type":"user","sessionId":"`+id+`"}`))
	from := f.side(2, id)
	files := map[string]string{
		"subagents/agent-a1.jsonl":                     lines(`{"type":"user","agentId":"a1"}`),
		"subagents/workflows/w1/agent-a2.jsonl":        lines(`{"type":"user","agentId":"a2"}`),
		"tool-results/toolu_01.txt":                    "a large tool output\n",
		"tool-results/nested/toolu_02-structured.json": `{"big":true}`,
	}
	for rel, body := range files {
		write(t, filepath.Join(from, filepath.FromSlash(rel)), body)
	}
	write(t, filepath.Join(from, "subagents", "agent-a3.jsonl"), lines(`{"agentId":"a3"}`)+`{"half`)
	write(t, filepath.Join(f.side(2, other), "tool-results", "x.txt"), "not this one\n")
	// The copy's own are open to everybody to read, so a copy that kept
	// their modes would be seen.
	if runtime.GOOS != "windows" {
		openUp(t, from)
	}

	f.resume(id)
	if got := read(t, f.transcript(1, id)); got != read(t, f.transcript(2, id)) {
		t.Fatalf("the transcript: %q", got)
	}
	to := f.side(1, id)
	sameTree(t, to,
		"subagents/", "subagents/agent-a1.jsonl", "subagents/agent-a3.jsonl", "subagents/workflows/", "subagents/workflows/w1/",
		"subagents/workflows/w1/agent-a2.jsonl",
		"tool-results/", "tool-results/toolu_01.txt", "tool-results/nested/", "tool-results/nested/toolu_02-structured.json")
	for rel, body := range files {
		if got := read(t, filepath.Join(to, filepath.FromSlash(rel))); got != body {
			t.Fatalf("%s holds %q, want %q", rel, got, body)
		}
	}
	if got := read(t, filepath.Join(to, "subagents", "agent-a3.jsonl")); got != lines(`{"agentId":"a3"}`) {
		t.Fatalf("a running subagent's transcript lands to its last complete line: %q", got)
	}
	if _, err := os.Lstat(f.side(1, other)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("another conversation's folder came along: %v", err)
	}
	if runtime.GOOS != "windows" {
		_ = filepath.WalkDir(to, func(p string, d os.DirEntry, err error) error {
			if err != nil {
				t.Fatal(err)
			}
			info, _ := d.Info()
			want := os.FileMode(0o600)
			if d.IsDir() {
				want = 0o700
			}
			if info.Mode().Perm() != want {
				t.Fatalf("%s is %v, want %v", p, info.Mode().Perm(), want)
			}
			return nil
		})
	}
	f.noWarning()
}

// openUp makes every file under root 0644 and every folder 0755, and fails
// unless they read so.
func openUp(t *testing.T, root string) {
	t.Helper()
	err := filepath.WalkDir(root, func(p string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		mode := os.FileMode(0o644)
		if d.IsDir() {
			mode = 0o755
		}
		if err := os.Chmod(p, mode); err != nil {
			return err
		}
		if got := stat(t, p).Mode().Perm(); got != mode {
			t.Fatalf("%s is %v after a chmod to %v", p, got, mode)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}

// TestCopyForResume_ANewestTranscriptHasWhatIsMissingBesideItFilled: a
// target whose transcript is the newest already keeps it as it is, and the
// files beside it that it lacks are filled from a copy that holds the same
// conversation, or a start of it; a file there it has stays its own.
func TestCopyForResume_ANewestTranscriptHasWhatIsMissingBesideItFilled(t *testing.T) {
	for _, name := range []string{"the same", "a start of it"} {
		t.Run(name, func(t *testing.T) {
			f := newFixture(t)
			id := "01a00000-0000-7000-8000-00000000b007"
			mine, theirs := f.transcript(1, id), f.transcript(2, id)
			first, more := `{"type":"user","message":{"content":"one"}}`, `{"type":"user","message":{"content":"two"}}`
			write(t, mine, lines(first, more))
			if name == "the same" {
				write(t, theirs, lines(first, more))
			} else {
				write(t, theirs, lines(first))
			}
			from, to := f.side(2, id), f.side(1, id)
			write(t, filepath.Join(from, "subagents", "agent-f1.jsonl"), lines(`{"agentId":"f1"}`))
			write(t, filepath.Join(from, "tool-results", "toolu_01.txt"), "two's\n")
			write(t, filepath.Join(from, "tool-results", "mine.txt"), "two's, different\n")
			write(t, filepath.Join(to, "tool-results", "mine.txt"), "one's own\n")
			now := time.Now()
			at(t, mine, now.Add(-time.Hour))
			at(t, theirs, now.Add(-2*time.Hour))
			before := stat(t, mine)

			f.resume(id)
			untouched(t, mine, before, lines(first, more))
			sameTree(t, to, "subagents/", "subagents/agent-f1.jsonl", "tool-results/", "tool-results/mine.txt", "tool-results/toolu_01.txt")
			if got := read(t, filepath.Join(to, "tool-results", "mine.txt")); got != "one's own\n" {
				t.Fatalf("a file the target has stays its own: %q", got)
			}
			f.noWarning()
		})
	}
}

// TestCopyForResume_ALinkBesideTheTranscriptIsNotFollowed: a link in the
// copy's folder, to a file or to a folder outside it, is neither followed nor
// copied, and is no failure; a folder beside the transcript that is itself a
// link brings nothing, and the transcript is still copied.
func TestCopyForResume_ALinkBesideTheTranscriptIsNotFollowed(t *testing.T) {
	t.Run("inside", func(t *testing.T) {
		f := newFixture(t)
		id := "01a00000-0000-7000-8000-00000000b008"
		write(t, f.transcript(2, id), lines(`{"type":"user"}`))
		from := f.side(2, id)
		write(t, filepath.Join(from, "tool-results", "toolu_01.txt"), "plain\n")
		outside := filepath.Join(f.dir, "outside")
		write(t, filepath.Join(outside, "secret.txt"), "not the conversation's\n")
		symlink(t, filepath.Join(outside, "secret.txt"), filepath.Join(from, "tool-results", "toolu_02.txt"))
		symlink(t, outside, filepath.Join(from, "subagents"))

		f.resume(id)
		sameTree(t, f.side(1, id), "tool-results/", "tool-results/toolu_01.txt")
		f.noWarning()
	})
	t.Run("the folder", func(t *testing.T) {
		f := newFixture(t)
		id := "01a00000-0000-7000-8000-00000000b009"
		write(t, f.transcript(2, id), lines(`{"type":"user"}`))
		outside := filepath.Join(f.dir, "outside")
		write(t, filepath.Join(outside, "tool-results", "toolu_01.txt"), "elsewhere\n")
		symlink(t, outside, f.side(2, id))

		f.resume(id)
		if _, err := os.Stat(f.transcript(1, id)); err != nil {
			t.Fatalf("the transcript is still copied: %v", err)
		}
		if _, err := os.Lstat(f.side(1, id)); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("nothing comes through a linked folder: %v", err)
		}
		f.noWarning()
	})
}

func symlink(t *testing.T, old, new string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(new), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(old, new); err != nil {
		t.Skipf("no symbolic links here: %v", err)
	}
}

// TestCopyForResume_OneResumeBringsAtMost5000FilesBesideIt: the files beside
// a transcript past the 5,000 one resume brings are left for a later one,
// which the store's Warn is told, and the next resume brings them.
func TestCopyForResume_OneResumeBringsAtMost5000FilesBesideIt(t *testing.T) {
	f := newFixture(t)
	id := "01a00000-0000-7000-8000-00000000b00a"
	write(t, f.transcript(2, id), lines(`{"type":"user"}`))
	from := filepath.Join(f.side(2, id), "tool-results")
	if err := os.MkdirAll(from, 0o700); err != nil {
		t.Fatal(err)
	}
	const n = 5001
	for i := range n {
		if err := os.WriteFile(filepath.Join(from, fmt.Sprintf("toolu_%05d.txt", i)), []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	began := time.Now()
	f.resume(id)
	t.Logf("one resume brought 5000 files in %v", time.Since(began))
	to := filepath.Join(f.side(1, id), "tool-results")
	if got := len(tree(t, to)); got != 5000 {
		t.Fatalf("one resume brought %d files, want 5000", got)
	}
	want := fmt.Sprintf("conversation %s came to %s without %d more of the files kept beside it, past what one resume brings; a later resume brings them",
		id[:8], f.st.Find(1), n-5000)
	if !slices.Equal(f.warned, []string{want}) {
		t.Fatalf("the store was told %q, want %q", f.warned, want)
	}

	f.warned = nil
	f.resume(id)
	if got := len(tree(t, to)); got != n {
		t.Fatalf("the next resume left %d files, want all %d", got, n)
	}
	f.noWarning()
}

// TestCopyForResume_AFileThatCannotBeBroughtIsToldAndTheTranscriptCopies: a
// folder beside the transcript that cannot be read is told to the store's
// Warn, what can be read still comes, and the transcript's copy does not
// fail because of it.
func TestCopyForResume_AFileThatCannotBeBroughtIsToldAndTheTranscriptCopies(t *testing.T) {
	if runtime.GOOS == "windows" || os.Getuid() == 0 {
		t.Skip("needs a folder its owner cannot read")
	}
	f := newFixture(t)
	id := "01a00000-0000-7000-8000-00000000b00b"
	write(t, f.transcript(2, id), lines(`{"type":"user"}`))
	from := f.side(2, id)
	write(t, filepath.Join(from, "tool-results", "toolu_01.txt"), "plain\n")
	locked := filepath.Join(from, "subagents")
	write(t, filepath.Join(locked, "agent-i1.jsonl"), lines(`{"agentId":"i1"}`))
	if err := os.Chmod(locked, 0); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(locked, 0o700) })

	f.resume(id)
	if got := read(t, f.transcript(1, id)); got != lines(`{"type":"user"}`) {
		t.Fatalf("the transcript: %q", got)
	}
	sameTree(t, f.side(1, id), "tool-results/", "tool-results/toolu_01.txt")
	prefix := fmt.Sprintf("conversation %s came to %s without 1 of the files kept beside it: ", id[:8], f.st.Find(1))
	if len(f.warned) != 1 || !strings.HasPrefix(f.warned[0], prefix) {
		t.Fatalf("the store was told %q, want one warning beginning %q", f.warned, prefix)
	}
}
