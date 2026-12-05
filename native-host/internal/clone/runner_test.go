package clone

import (
	"bytes"
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/tonbiattack/github-bulk-cloner/native-host/internal/protocol"
	"github.com/tonbiattack/github-bulk-cloner/native-host/internal/validate"
)

func newRunner(t *testing.T) (*Runner, string) {
	t.Helper()
	root := t.TempDir()
	real, err := validate.Root(root)
	if err != nil {
		t.Fatalf("root: %v", err)
	}
	return &Runner{Root: real, Timeout: 30 * time.Second, Log: &bytes.Buffer{}}, real
}

func TestCloneRejectsInvalidSpecBeforeRunning(t *testing.T) {
	runner, root := newRunner(t)

	for _, spec := range []string{"", "owner", "owner/repo/extra", "../escape", "owner/-repo"} {
		result := runner.Clone(context.Background(), "r1", spec)
		if result.Status != protocol.StatusFailed {
			t.Errorf("Clone(%q) status = %q, want failed", spec, result.Status)
		}
		if result.Message == "" {
			t.Errorf("Clone(%q) should explain the failure", spec)
		}
	}

	// Nothing may have been created for a rejected spec.
	entries, err := os.ReadDir(root)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 0 {
		t.Fatalf("rejected specs created entries: %v", entries)
	}
}

func TestCloneSkipsExistingDirectory(t *testing.T) {
	runner, root := newRunner(t)

	// The layout is flat: <root>/<repo>.
	target := filepath.Join(root, "repo")
	if err := os.MkdirAll(target, 0o755); err != nil {
		t.Fatal(err)
	}
	marker := filepath.Join(target, "keep.txt")
	if err := os.WriteFile(marker, []byte("do not touch"), 0o644); err != nil {
		t.Fatal(err)
	}

	result := runner.Clone(context.Background(), "r1", "owner/repo")
	if result.Status != protocol.StatusSkipped {
		t.Fatalf("status = %q, want skipped (%s)", result.Status, result.Message)
	}
	if result.ExistingGitRepo == nil || *result.ExistingGitRepo {
		t.Fatalf("existingGitRepo = %v, want false", result.ExistingGitRepo)
	}

	// The existing content must be untouched.
	data, err := os.ReadFile(marker)
	if err != nil {
		t.Fatalf("existing file was removed: %v", err)
	}
	if string(data) != "do not touch" {
		t.Fatalf("existing file was modified: %q", data)
	}
}

func TestCloneSkipsExistingGitRepo(t *testing.T) {
	runner, root := newRunner(t)

	target := filepath.Join(root, "repo")
	if err := os.MkdirAll(filepath.Join(target, ".git"), 0o755); err != nil {
		t.Fatal(err)
	}

	result := runner.Clone(context.Background(), "r1", "owner/repo")
	if result.Status != protocol.StatusSkipped {
		t.Fatalf("status = %q, want skipped", result.Status)
	}
	if result.ExistingGitRepo == nil || !*result.ExistingGitRepo {
		t.Fatalf("existingGitRepo = %v, want true", result.ExistingGitRepo)
	}
}

func TestCloneReportsMissingGit(t *testing.T) {
	runner, _ := newRunner(t)
	runner.GitPath = filepath.Join(t.TempDir(), "definitely-not-git")

	if err := runner.CheckTools(); err == nil {
		t.Fatal("CheckTools should fail when git is absent")
	}
}

func TestSuccessOutcomeFlagsEmptyRepository(t *testing.T) {
	runner, root := newRunner(t)

	emptyTarget := filepath.Join(root, "empty")
	if err := os.MkdirAll(filepath.Join(emptyTarget, ".git"), 0o755); err != nil {
		t.Fatal(err)
	}
	empty := runner.successOutcome(emptyTarget, protocol.Result{Repository: "owner/empty"})
	if empty.Status != protocol.StatusSuccess {
		t.Fatalf("status = %q, want success", empty.Status)
	}
	if !empty.Empty {
		t.Fatal("clone of a repository with only .git was not flagged as empty")
	}

	fullTarget := filepath.Join(root, "full")
	if err := os.MkdirAll(filepath.Join(fullTarget, ".git"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(fullTarget, "README.md"), []byte("content"), 0o644); err != nil {
		t.Fatal(err)
	}
	full := runner.successOutcome(fullTarget, protocol.Result{Repository: "owner/full"})
	if full.Empty {
		t.Fatal("clone with a working tree was flagged as empty")
	}
}

func TestIsEmptyWorktree(t *testing.T) {
	root := t.TempDir()

	withGit := filepath.Join(root, "with-git")
	if err := os.MkdirAll(filepath.Join(withGit, ".git"), 0o755); err != nil {
		t.Fatal(err)
	}
	if !isEmptyWorktree(withGit) {
		t.Error("directory holding only .git should be empty")
	}

	// An unreadable or missing directory must never be reported as empty.
	if isEmptyWorktree(filepath.Join(root, "missing")) {
		t.Error("missing directory reported as empty")
	}
}

func TestTargetPathDoesNotTouchDisk(t *testing.T) {
	runner, root := newRunner(t)

	got, err := runner.TargetPath("owner/repo")
	if err != nil {
		t.Fatalf("TargetPath: %v", err)
	}
	// The layout is flat, so the owner is not part of the path.
	want := filepath.Join(root, "repo")
	if got != want {
		t.Fatalf("TargetPath = %q, want %q", got, want)
	}
	if _, err := os.Stat(got); !os.IsNotExist(err) {
		t.Fatal("TargetPath must not create directories")
	}
}

func TestSanitizeRedactsCredentials(t *testing.T) {
	cases := map[string]string{
		"https://user:token@github.com/o/r.git": "https://***@github.com/o/r.git",
		"fatal: https://ghp_secret@github.com/o/r": "fatal: https://***@github.com/o/r",
	}
	for in, want := range cases {
		if got := sanitize(in); got != want {
			t.Errorf("sanitize(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestSanitizeCapsLength(t *testing.T) {
	got := sanitize(strings.Repeat("x", maxMessageLen*2))
	if len(got) > maxMessageLen+len("…") {
		t.Fatalf("sanitize did not cap length: %d", len(got))
	}
}

func TestSanitizeCollapsesWhitespace(t *testing.T) {
	if got := sanitize("a\n\tb   c"); got != "a b c" {
		t.Fatalf("sanitize = %q, want %q", got, "a b c")
	}
}

func TestIsAuthFailure(t *testing.T) {
	auth := &toolError{err: os.ErrPermission, output: "fatal: Authentication failed for 'https://github.com/o/r'"}
	if !isAuthFailure(auth) {
		t.Error("authentication failure not detected")
	}
	notAuth := &toolError{err: os.ErrPermission, output: "fatal: destination path already exists"}
	if isAuthFailure(notAuth) {
		t.Error("non-auth failure misdetected as auth failure")
	}
	if isAuthFailure(os.ErrNotExist) {
		t.Error("plain error misdetected as auth failure")
	}
}

func TestDescribeProducesActionableMessages(t *testing.T) {
	cases := map[string]string{
		"fatal: repository 'https://github.com/o/r/' not found": "リポジトリが見つかりません",
		"fatal: Authentication failed":                          "認証に失敗しました",
		"fatal: could not resolve host: github.com":             "ネットワークに接続できません",
		"GraphQL: Could not resolve to a Repository with the name 'o/r'.": "リポジトリが見つかりません",
	}
	for output, want := range cases {
		got := describe(&toolError{err: os.ErrInvalid, output: output})
		if !strings.Contains(got, want) {
			t.Errorf("describe(%q) = %q, want it to contain %q", output, got, want)
		}
	}
}

// TestDescribeExplainsBlockedPulls checks that the reasons a fast-forward can
// be impossible reach the user as instructions rather than raw git output.
func TestDescribeExplainsBlockedPulls(t *testing.T) {
	cases := [][2]string{
		{"fatal: Not possible to fast-forward, aborting.", "fast-forward できません"},
		{"error: Your local changes to the following files would be overwritten by merge:", "未コミットの変更"},
		{"There is no tracking information for the current branch.", "更新先のブランチが設定されていません"},
		{"fatal: couldn't find remote ref main", "更新先のブランチが見つかりません"},
		{"You are not currently on a branch.", "ブランチから外れている"},
		{"fatal: couldn't find remote ref refs/heads/main\nfatal: no such ref was fetched", "更新先のブランチが見つかりません"},
	}
	for _, c := range cases {
		got := describe(&toolError{err: os.ErrInvalid, output: c[0]})
		if !strings.Contains(got, c[1]) {
			t.Errorf("describe(%q) = %q, want it to contain %q", c[0], got, c[1])
		}
	}
}

// TestCloneRealRepository performs an actual clone when the environment allows
// it. It is skipped in short mode and when git or the network is unavailable.
func TestCloneRealRepository(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping network clone in short mode")
	}
	if runtime.GOOS != "windows" && os.Getenv("CI") == "" {
		t.Skip("real clone test targets the Windows MVP")
	}

	runner, root := newRunner(t)
	if err := runner.CheckTools(); err != nil {
		t.Skipf("git unavailable: %v", err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()

	result := runner.Clone(ctx, "real", "octocat/Hello-World")
	if result.Status != protocol.StatusSuccess {
		t.Skipf("network clone unavailable: %s (%s)", result.Status, result.Message)
	}
	if !validate.IsGitRepo(result.Path) {
		t.Fatalf("clone reported success but %q is not a Git repository", result.Path)
	}
	if !validate.Contains(root, result.Path) {
		t.Fatalf("clone landed outside root: %q", result.Path)
	}

	// A second run must skip rather than overwrite.
	again := runner.Clone(ctx, "real", "octocat/Hello-World")
	if again.Status != protocol.StatusSkipped {
		t.Fatalf("second clone status = %q, want skipped", again.Status)
	}
	if again.ExistingGitRepo == nil || !*again.ExistingGitRepo {
		t.Fatalf("second clone existingGitRepo = %v, want true", again.ExistingGitRepo)
	}
}

// runGit runs git with fixed arguments in dir, failing the test on error.
func runGit(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", args...)
	if dir != "" {
		cmd.Dir = dir
	}
	cmd.Env = append(os.Environ(), "GIT_TERMINAL_PROMPT=0")
	output, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, output)
	}
	return strings.TrimSpace(string(output))
}

func writeTestFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatalf("write %s: %v", path, err)
	}
}

func TestPullRejectsInvalidSpec(t *testing.T) {
	runner, root := newRunner(t)

	for _, spec := range []string{"", "owner", "owner/repo/extra", "../escape", "owner/-repo"} {
		result := runner.Pull(context.Background(), "p1", spec)
		if result.Status != protocol.StatusFailed {
			t.Errorf("Pull(%q) status = %q, want failed", spec, result.Status)
		}
		if result.Message == "" {
			t.Errorf("Pull(%q) should explain the failure", spec)
		}
	}

	entries, err := os.ReadDir(root)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 0 {
		t.Fatalf("rejected specs created entries: %v", entries)
	}
}

func TestPullRequiresExistingRepository(t *testing.T) {
	runner, root := newRunner(t)

	missing := runner.Pull(context.Background(), "p1", "owner/repo")
	if missing.Status != protocol.StatusFailed {
		t.Fatalf("missing repository status = %q, want failed", missing.Status)
	}
	if !strings.Contains(missing.Message, "clone") {
		t.Fatalf("message should point at clone first: %q", missing.Message)
	}

	plain := filepath.Join(root, "repo")
	if err := os.MkdirAll(plain, 0o755); err != nil {
		t.Fatal(err)
	}
	notGit := runner.Pull(context.Background(), "p2", "owner/repo")
	if notGit.Status != protocol.StatusFailed {
		t.Fatalf("non-repository status = %q, want failed", notGit.Status)
	}
	if !strings.Contains(notGit.Message, "Git") {
		t.Fatalf("message should say it is not a Git repository: %q", notGit.Message)
	}
}

func TestPullRefusesDifferentRepository(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git unavailable")
	}

	runner, root := newRunner(t)
	target := filepath.Join(root, "repo")
	runGit(t, "", "init", "-q", target)
	runGit(t, target, "remote", "add", "origin", "https://github.com/other/project.git")

	result := runner.Pull(context.Background(), "p1", "owner/repo")
	if result.Status != protocol.StatusConflict {
		t.Fatalf("status = %q (%s), want conflict", result.Status, result.Message)
	}
	if result.ExistingRepository != "other/project" {
		t.Fatalf("existingRepository = %q, want other/project", result.ExistingRepository)
	}
}

// TestPullFastForwardsAndThenReportsUpToDate exercises the update end to end
// without the network: the GitHub origin URL is rewritten to a local bare
// repository, so git really fetches and fast-forwards.
func TestPullFastForwardsAndThenReportsUpToDate(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git unavailable")
	}

	runner, root := newRunner(t)
	base := t.TempDir()

	src := filepath.Join(base, "src")
	if err := os.MkdirAll(src, 0o755); err != nil {
		t.Fatal(err)
	}
	runGit(t, src, "init", "-q", "-b", "main")
	writeTestFile(t, filepath.Join(src, "README.md"), "one\n")
	runGit(t, src, "add", ".")
	runGit(t, src, "-c", "user.name=test", "-c", "user.email=test@example.com", "commit", "-q", "-m", "one")

	bare := filepath.Join(base, "remote.git")
	runGit(t, "", "clone", "-q", "--bare", src, bare)

	target := filepath.Join(root, "repo")
	runGit(t, "", "clone", "-q", bare, target)
	runGit(t, target, "remote", "set-url", "origin", "https://github.com/owner/repo.git")

	// Point the GitHub URL at the local bare repository.
	fileURL := "file:///" + strings.TrimPrefix(strings.ReplaceAll(bare, `\`, "/"), "/")
	runGit(t, target, "config", "url."+fileURL+".insteadOf", "https://github.com/owner/repo.git")

	writeTestFile(t, filepath.Join(src, "README.md"), "two\n")
	runGit(t, src, "-c", "user.name=test", "-c", "user.email=test@example.com", "commit", "-qam", "two")
	runGit(t, src, "push", "-q", bare, "main")

	result := runner.Pull(context.Background(), "p1", "owner/repo")
	if result.Status != protocol.StatusSuccess {
		t.Fatalf("status = %q (%s), want success", result.Status, result.Message)
	}
	data, err := os.ReadFile(filepath.Join(target, "README.md"))
	if err != nil {
		t.Fatalf("read updated file: %v", err)
	}
	if strings.TrimSpace(string(data)) != "two" {
		t.Fatalf("working tree not updated: %q", data)
	}

	again := runner.Pull(context.Background(), "p2", "owner/repo")
	if again.Status != protocol.StatusSkipped {
		t.Fatalf("second pull status = %q (%s), want skipped", again.Status, again.Message)
	}
	if again.Message != "既に最新です" {
		t.Fatalf("second pull message = %q", again.Message)
	}
}
