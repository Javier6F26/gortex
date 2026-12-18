package indexer

import (
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/graph/store_sqlite"
	"github.com/zzet/gortex/internal/search"
)

func TestCleanupLegacyUnprefixedArtifacts(t *testing.T) {
	store, err := store_sqlite.Open(filepath.Join(t.TempDir(), "store.sqlite"))
	require.NoError(t, err)
	t.Cleanup(func() { _ = store.Close() })
	g := graph.Store(store)

	rootA := t.TempDir()
	rootB := t.TempDir()
	store.AddNode(&graph.Node{
		ID: "repo-a/a.go::Foo", Name: "Foo", Kind: graph.KindFunction,
		FilePath: "repo-a/a.go", RepoPrefix: "repo-a", Language: "go",
	})
	store.AddNode(&graph.Node{
		ID: "a.go::Foo", Name: "Foo", Kind: graph.KindFunction,
		FilePath: "a.go", Language: "go",
	})
	// Los nodos globales sintéticos llevan el prefijo vacío por diseño y
	// deben sobrevivir a la limpieza.
	store.AddNode(&graph.Node{
		ID: "module::go:fs", Name: "fs", Kind: graph.KindModule,
	})
	require.NoError(t, store.SetFileMetas("repo-a", []graph.FileMetaRow{
		{FilePath: "repo-a/a.go", ContentHash: "hash-a", Size: 10, NodeCount: 1},
	}))
	require.NoError(t, store.SetFileMetas("", []graph.FileMetaRow{
		{FilePath: "a.go", ContentHash: "hash-a", Size: 10, NodeCount: 1},
	}))
	require.NoError(t, store.SetRepoIndexState(graph.RepoIndexState{
		RepoPrefix: "repo-a", IndexedSHA: "sha-a",
	}))
	require.NoError(t, store.SetRepoIndexState(graph.RepoIndexState{
		RepoPrefix: "", IndexedSHA: "sha-old",
	}))
	require.NoError(t, store.BulkSetFileMtimes("repo-a", map[string]int64{"a.go": 1}))
	require.NoError(t, store.BulkSetFileMtimes("", map[string]int64{"a.go": 1}))

	mi := NewMultiIndexer(g, newTestRegistry(), search.NewBM25(), newTestConfigManager(t), zap.NewNop())
	mi.mu.Lock()
	mi.repos["repo-a"] = &RepoMetadata{RepoPrefix: "repo-a", RootPath: rootA}
	mi.repos["repo-b"] = &RepoMetadata{RepoPrefix: "repo-b", RootPath: rootB}
	mi.mu.Unlock()

	assert.Equal(t, 1, mi.CleanupLegacyUnprefixedArtifacts())
	assert.Nil(t, g.GetNode("a.go::Foo"), "stale unprefixed node must be evicted")
	assert.NotNil(t, g.GetNode("repo-a/a.go::Foo"), "prefixed node must stay")
	assert.NotNil(t, g.GetNode("module::go:fs"), "synthetic global node must stay")

	metaReader := g.(graph.FileMetaReader)
	unprefixed, err := metaReader.FileMetasForRepo("")
	require.NoError(t, err)
	assert.Empty(t, unprefixed)
	prefixed, err := metaReader.FileMetasForRepo("repo-a")
	require.NoError(t, err)
	assert.Len(t, prefixed, 1)

	stateReader := g.(graph.RepoIndexStateReader)
	_, found, err := stateReader.GetRepoIndexState("")
	require.NoError(t, err)
	assert.False(t, found, "stale empty-prefix repo_index_state row must be removed")
	_, found, err = stateReader.GetRepoIndexState("repo-a")
	require.NoError(t, err)
	assert.True(t, found)

	assert.Empty(t, g.(graph.FileMtimeReader).LoadFileMtimes(""))
	assert.Len(t, g.(graph.FileMtimeReader).LoadFileMtimes("repo-a"), 1)
	assert.Equal(t, 0, mi.CleanupLegacyUnprefixedArtifacts(), "cleanup must be idempotent")
}
