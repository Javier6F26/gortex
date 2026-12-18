package indexer

import (
	"context"
	"os"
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
	"github.com/zzet/gortex/internal/search"
)

// TestRemint_PrefixesIncrementalUpdates reproduce el fallo del primer repo
// perdiendo su prefijo en las actualizaciones incrementales después de que
// el repo único se re-mintee al entrar en modo multi-repo.
func TestRemint_PrefixesIncrementalUpdates(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git binary not available in PATH")
	}

	initRepo := func(name string) string {
		dir := filepath.Join(t.TempDir(), name)
		require.NoError(t, os.MkdirAll(dir, 0o755))
		runGit(t, dir, "init", "-q", "-b", "main")
		runGit(t, dir, "config", "user.email", "test@example.com")
		runGit(t, dir, "config", "user.name", "Test")
		runGit(t, dir, "config", "commit.gpgsign", "false")
		writeFile(t, filepath.Join(dir, "main.go"), "package main\n\nfunc Hello() {}\n")
		runGit(t, dir, "add", ".")
		runGit(t, dir, "commit", "-q", "-m", "first")
		return dir
	}

	dirA := initRepo("repo-a")
	dirB := initRepo("repo-b")

	store, err := store_sqlite.Open(filepath.Join(t.TempDir(), "store.sqlite"))
	require.NoError(t, err)
	t.Cleanup(func() { _ = store.Close() })

	g := graph.Store(store)
	cm := newTestConfigManager(t)
	mi := NewMultiIndexer(g, newTestRegistry(), search.NewBM25(), cm, zap.NewNop())
	ctx := context.Background()

	// The lone repo is indexed unprefixed, as in single-repo mode.
	_, err = mi.TrackRepoCtx(ctx, config.RepoEntry{Path: dirA, Name: "repo-a"})
	require.NoError(t, err)
	require.NotNil(t, g.GetNode("main.go::Hello"))

	// The daemon attaches the live watcher while the repo is still lone.
	mw, err := NewMultiWatcher(mi, map[string]config.WatchConfig{}, zap.NewNop())
	require.NoError(t, err)
	t.Cleanup(func() { _ = mw.Stop() })
	require.NoError(t, mw.AddRepo("repo-a", config.WatchConfig{Enabled: true, DebounceMs: 50}))

	// Tracking a second repo re-mints repo-a with its prefix.
	_, err = mi.TrackRepoCtx(ctx, config.RepoEntry{Path: dirB, Name: "repo-b"})
	require.NoError(t, err)
	require.Equal(t, "repo-a", mi.GetIndexer("repo-a").RepoPrefix())

	// A new commit in repo-a must be applied under repo-a/ by every
	// incremental path (git-watcher and file watcher).
	writeFile(t, filepath.Join(dirA, "b.go"), "package main\n\nfunc AfterRemint() {}\n")
	runGit(t, dirA, "add", ".")
	runGit(t, dirA, "commit", "-q", "-m", "second")
	newSHA := gitHead(t, dirA)

	stateReader, ok := g.(graph.RepoIndexStateReader)
	require.True(t, ok, "sqlite store must implement RepoIndexStateReader")
	metaReader, ok := g.(graph.FileMetaReader)
	require.True(t, ok, "sqlite store must implement FileMetaReader")

	require.Eventually(t, func() bool {
		st, found, err := stateReader.GetRepoIndexState("repo-a")
		if err != nil || !found || st.IndexedSHA != newSHA {
			return false
		}
		if g.GetNode("repo-a/b.go::AfterRemint") == nil {
			return false
		}
		rows, err := metaReader.FileMetasForRepo("repo-a")
		if err != nil {
			return false
		}
		foundPrefixed := false
		for _, r := range rows {
			if r.FilePath == "b.go" {
				return false
			}
			if r.FilePath == "repo-a/b.go" {
				foundPrefixed = true
			}
		}
		return foundPrefixed
	}, 15*time.Second, 100*time.Millisecond, "incremental update after re-mint must use the repo prefix")

	assert.Nil(t, g.GetNode("b.go::AfterRemint"), "no unprefixed node may be written after re-mint")
	unprefixedRows, err := metaReader.FileMetasForRepo("")
	require.NoError(t, err)
	assert.Empty(t, unprefixedRows, "no files row may be written under the empty prefix after re-mint")
}
