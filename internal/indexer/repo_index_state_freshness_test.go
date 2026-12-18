package indexer

import (
	"context"
	"errors"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/zzet/gortex/internal/config"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/graph/store_sqlite"
)

func initFreshnessGitRepo(t *testing.T) string {
	t.Helper()
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git binary not available in PATH")
	}
	repoDir := t.TempDir()
	runGit(t, repoDir, "init", "-q", "-b", "main")
	runGit(t, repoDir, "config", "user.email", "test@example.com")
	runGit(t, repoDir, "config", "user.name", "Test")
	runGit(t, repoDir, "config", "commit.gpgsign", "false")
	writeFile(t, filepath.Join(repoDir, "a.go"), "package main\n\nfunc Alpha() {}\n")
	writeFile(t, filepath.Join(repoDir, "b.go"), "package main\n\nfunc Beta() {}\n")
	runGit(t, repoDir, "add", ".")
	runGit(t, repoDir, "commit", "-q", "-m", "first")
	return repoDir
}

func openFreshnessIndexer(t *testing.T, repoDir string) (*Indexer, *store_sqlite.Store, graph.RepoIndexStateReader) {
	t.Helper()
	store, err := store_sqlite.Open(filepath.Join(t.TempDir(), "store.sqlite"))
	require.NoError(t, err)
	t.Cleanup(func() { _ = store.Close() })
	reader, ok := graph.Store(store).(graph.RepoIndexStateReader)
	require.True(t, ok, "sqlite store must implement RepoIndexStateReader")

	idx := New(graph.Store(store), newTestRegistry(), config.IndexConfig{Workers: 1}, zap.NewNop())
	idx.SetRepoPrefix("repo")
	idx.SetRootPath(repoDir)
	_, err = idx.IndexCtx(context.Background(), repoDir)
	require.NoError(t, err)
	return idx, store, reader
}

func requireFreshnessSHA(t *testing.T, reader graph.RepoIndexStateReader, want string, timeout time.Duration) {
	t.Helper()
	require.Eventuallyf(t, func() bool {
		st, found, err := reader.GetRepoIndexState("repo")
		return err == nil && found && st.IndexedSHA == want
	}, timeout, 25*time.Millisecond, "repo_index_state.indexed_sha did not reach %s", want)
}

// TestGitWatcher_StartCatchesUpDriftFromPersistedState covers the
// "commit landed before/while the git-watcher was starting" bug: Start
// used to seed lastSHA with the current HEAD, silently adopting a commit
// the warmup full index never applied. Seeding from repo_index_state and
// scheduling a reconcile when it differs from HEAD makes the watcher
// catch up immediately.
func TestGitWatcher_StartCatchesUpDriftFromPersistedState(t *testing.T) {
	repoDir := initFreshnessGitRepo(t)
	firstSHA := gitHead(t, repoDir)
	idx, _, reader := openFreshnessIndexer(t, repoDir)

	// A commit lands after the full index persisted its freshness row and
	// before the git-watcher starts (the warmup race window).
	writeFile(t, filepath.Join(repoDir, "c.go"), "package main\n\nfunc Gamma() {}\n")
	runGit(t, repoDir, "add", ".")
	runGit(t, repoDir, "commit", "-q", "-m", "during warmup")
	secondSHA := gitHead(t, repoDir)
	require.NotEqual(t, firstSHA, secondSHA)

	requireFreshnessSHA(t, reader, firstSHA, time.Second)

	gw, err := NewGitWatcher(repoDir, idx, zap.NewNop())
	require.NoError(t, err)
	gw.debounce = 50 * time.Millisecond
	drained := make(chan int, 1)
	gw.drained = func(n int) {
		select {
		case drained <- n:
		default:
		}
	}
	require.NoError(t, gw.Start())
	t.Cleanup(func() { _ = gw.Stop() })

	select {
	case <-drained:
	case <-time.After(10 * time.Second):
		t.Fatal("git watcher did not reconcile persisted-state drift at startup")
	}
	requireFreshnessSHA(t, reader, secondSHA, 2*time.Second)
	st, found, err := reader.GetRepoIndexState("repo")
	require.NoError(t, err)
	require.True(t, found)
	assert.False(t, st.Dirty, "working tree is clean after the commit")
}

// TestWatcher_FsnotifyCatchUpRestampsFreshness guards the fsnotify/poller
// freshness path when no GitWatcher is running: once the commit's changed
// file has been re-indexed, the freshness row must advance to HEAD instead
// of staying pinned at the full-index commit.
func TestWatcher_FsnotifyCatchUpRestampsFreshness(t *testing.T) {
	repoDir := initFreshnessGitRepo(t)
	firstSHA := gitHead(t, repoDir)
	idx, _, reader := openFreshnessIndexer(t, repoDir)

	w, err := NewWatcher(idx, config.WatchConfig{
		Enabled:    true,
		DebounceMs: 10,
		Exclude:    []string{"**/.git/**"},
	}, zap.NewNop())
	require.NoError(t, err)
	require.NoError(t, w.Start([]string{repoDir}))
	t.Cleanup(func() { _ = w.Stop() })

	writeFile(t, filepath.Join(repoDir, "a.go"), "package main\n\nfunc Alpha2() {}\n")
	runGit(t, repoDir, "add", ".")
	runGit(t, repoDir, "commit", "-q", "-m", "second")
	secondSHA := gitHead(t, repoDir)
	require.NotEqual(t, firstSHA, secondSHA)

	requireFreshnessSHA(t, reader, secondSHA, 10*time.Second)
}

// TestWatcher_RestampWaitsForAllChangedPaths guards against stamping a
// multi-file commit after only the first changed file has been patched:
// the diff probe must leave the row at the old SHA until every changed
// path is fresh, then advance it.
func TestWatcher_RestampWaitsForAllChangedPaths(t *testing.T) {
	repoDir := initFreshnessGitRepo(t)
	firstSHA := gitHead(t, repoDir)
	idx, _, reader := openFreshnessIndexer(t, repoDir)

	writeFile(t, filepath.Join(repoDir, "a.go"), "package main\n\nfunc Alpha2() {}\n")
	writeFile(t, filepath.Join(repoDir, "b.go"), "package main\n\nfunc Beta2() {}\n")
	runGit(t, repoDir, "add", ".")
	runGit(t, repoDir, "commit", "-q", "-m", "touch both")
	secondSHA := gitHead(t, repoDir)
	require.NotEqual(t, firstSHA, secondSHA)

	w, err := NewWatcher(idx, config.WatchConfig{Enabled: false, DebounceMs: 10}, zap.NewNop())
	require.NoError(t, err)

	w.patchGraph(filepath.Join(repoDir, "a.go"), ChangeModified)
	st, found, err := reader.GetRepoIndexState("repo")
	require.NoError(t, err)
	require.True(t, found)
	assert.Equal(t, firstSHA, st.IndexedSHA,
		"one patched file must not stamp a commit whose other changed path is still stale")

	w.patchGraph(filepath.Join(repoDir, "b.go"), ChangeModified)
	requireFreshnessSHA(t, reader, secondSHA, 2*time.Second)
}

// TestGitWatcher_LinkedWorktreeCommitDetected guards the linked-worktree
// gitdir layout: HEAD lives in .git/worktrees/<name> but refs/heads and
// packed-refs live in the shared common dir. Watching only the worktree
// gitdir missed same-branch commits (HEAD content stays "ref: ...").
func TestGitWatcher_LinkedWorktreeCommitDetected(t *testing.T) {
	mainDir := initFreshnessGitRepo(t)
	wtDir := filepath.Join(t.TempDir(), "wt")
	runGit(t, mainDir, "worktree", "add", "-q", "-b", "wt-branch", wtDir)
	firstSHA := gitHead(t, wtDir)

	idx, _, reader := openFreshnessIndexer(t, wtDir)
	gw, err := NewGitWatcher(wtDir, idx, zap.NewNop())
	require.NoError(t, err)
	gw.debounce = 50 * time.Millisecond
	drained := make(chan int, 1)
	gw.drained = func(n int) {
		select {
		case drained <- n:
		default:
		}
	}
	require.NoError(t, gw.Start())
	t.Cleanup(func() { _ = gw.Stop() })

	writeFile(t, filepath.Join(wtDir, "a.go"), "package main\n\nfunc AlphaWT() {}\n")
	runGit(t, wtDir, "add", ".")
	runGit(t, wtDir, "commit", "-q", "-m", "worktree commit")
	secondSHA := gitHead(t, wtDir)
	require.NotEqual(t, firstSHA, secondSHA)

	select {
	case <-drained:
	case <-time.After(10 * time.Second):
		t.Fatal("git watcher did not reconcile a linked-worktree commit")
	}
	requireFreshnessSHA(t, reader, secondSHA, 2*time.Second)
}

// failingFlushStore wraps the sqlite store and fails FlushBulk so the
// full-index persistence order can be asserted without a real backend
// failure.
type failingFlushStore struct {
	*store_sqlite.Store
}

func (s *failingFlushStore) FlushBulk(string) error {
	return errors.New("synthetic bulk flush failure")
}

// TestIndexCtx_FlushBulkFailureDoesNotPersistFreshness guards the
// persistence ordering: repo_index_state and the file-mtime sidecar used
// to be written inside the IndexCtx body before the shadow/bulk defer ran
// FlushBulk, so a failed flush left a freshness row and mtimes claiming
// a graph that was never persisted. The deferred write must be skipped
// when FlushBulk fails.
func TestIndexCtx_FlushBulkFailureDoesNotPersistFreshness(t *testing.T) {
	repoDir := initFreshnessGitRepo(t)
	base, err := store_sqlite.Open(filepath.Join(t.TempDir(), "store.sqlite"))
	require.NoError(t, err)
	t.Cleanup(func() { _ = base.Close() })
	failing := &failingFlushStore{Store: base}

	idx := New(graph.Store(failing), newTestRegistry(), config.IndexConfig{Workers: 1}, zap.NewNop())
	idx.SetRepoPrefix("repo")
	_, err = idx.IndexCtx(context.Background(), repoDir)
	require.Error(t, err)
	require.ErrorContains(t, err, "synthetic bulk flush failure")

	reader, ok := graph.Store(base).(graph.RepoIndexStateReader)
	require.True(t, ok)
	_, found, gerr := reader.GetRepoIndexState("repo")
	require.NoError(t, gerr)
	assert.False(t, found, "failed FlushBulk must not leave a repo_index_state row")
	assert.Empty(t, base.LoadFileMtimes("repo"),
		"failed FlushBulk must not persist file mtimes for a graph that was never flushed")

	// A successful follow-up run still writes both after flushing.
	idx2 := New(graph.Store(base), newTestRegistry(), config.IndexConfig{Workers: 1}, zap.NewNop())
	idx2.SetRepoPrefix("repo")
	_, err = idx2.IndexCtx(context.Background(), repoDir)
	require.NoError(t, err)
	requireFreshnessSHA(t, reader, gitHead(t, repoDir), 2*time.Second)
	assert.NotEmpty(t, base.LoadFileMtimes("repo"))
}
