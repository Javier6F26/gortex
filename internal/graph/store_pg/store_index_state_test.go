package store_pg_test

import (
	"testing"

	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/graph/store_pg"
)

func TestStoreGeneration_ChangesOnStateAndFiles(t *testing.T) {
	skipIfNoPG(t)
	dsn, schema := createTestSchema(t)
	st := openHardenStore(t, store_pg.Config{DSN: dsn, Schema: schema})

	t0, err := st.StoreGeneration()
	if err != nil {
		t.Fatalf("StoreGeneration empty: %v", err)
	}
	t1, err := st.StoreGeneration()
	if err != nil {
		t.Fatalf("StoreGeneration empty again: %v", err)
	}
	if t0 != t1 {
		t.Fatalf("empty schema token is unstable: %q != %q", t0, t1)
	}

	if err := st.SetRepoIndexState(graph.RepoIndexState{
		RepoPrefix: "repoA", IndexedSHA: "sha1", IndexedAt: 100,
	}); err != nil {
		t.Fatalf("SetRepoIndexState repoA: %v", err)
	}
	t2, err := st.StoreGeneration()
	if err != nil {
		t.Fatalf("StoreGeneration after state: %v", err)
	}
	if t2 == t0 {
		t.Fatal("token must change after repo_index_state insert")
	}

	if err := st.SetFileMetas("repoA", []graph.FileMetaRow{
		{FilePath: "repoA/a.go", ContentHash: "hashA", Size: 3, NodeCount: 1},
	}); err != nil {
		t.Fatalf("SetFileMetas repoA: %v", err)
	}
	t3, err := st.StoreGeneration()
	if err != nil {
		t.Fatalf("StoreGeneration after file: %v", err)
	}
	if t3 == t2 {
		t.Fatal("token must change when files changes without repo_index_state changing")
	}

	if err := st.SetFileMetas("repoA", []graph.FileMetaRow{
		{FilePath: "repoA/a.go", ContentHash: "hashA2", Size: 3, NodeCount: 1},
	}); err != nil {
		t.Fatalf("SetFileMetas repoA update: %v", err)
	}
	t4, err := st.StoreGeneration()
	if err != nil {
		t.Fatalf("StoreGeneration after file update: %v", err)
	}
	if t4 == t3 {
		t.Fatal("token must change when an existing file's content hash changes")
	}

	if err := st.SetFileMetas("repoB", []graph.FileMetaRow{
		{FilePath: "repoB/b.go", ContentHash: "hashB", Size: 3, NodeCount: 1},
	}); err != nil {
		t.Fatalf("SetFileMetas repoB: %v", err)
	}
	t5, err := st.StoreGeneration()
	if err != nil {
		t.Fatalf("StoreGeneration after repoB: %v", err)
	}
	if t5 == t4 {
		t.Fatal("token must change when a new repo's files are added")
	}
}

func TestStoreGeneration_ReadOnlyFollowerSeesWriterChanges(t *testing.T) {
	skipIfNoPG(t)
	dsn, schema := createTestSchema(t)
	writer := openHardenStore(t, store_pg.Config{DSN: dsn, Schema: schema})
	reader := openHardenStore(t, store_pg.Config{DSN: dsn, Schema: schema, ReadOnly: true})

	t0, err := reader.StoreGeneration()
	if err != nil {
		t.Fatalf("reader StoreGeneration: %v", err)
	}
	if err := writer.SetRepoIndexState(graph.RepoIndexState{
		RepoPrefix: "repoA", IndexedSHA: "sha1", IndexedAt: 100,
	}); err != nil {
		t.Fatalf("writer SetRepoIndexState: %v", err)
	}
	t1, err := reader.StoreGeneration()
	if err != nil {
		t.Fatalf("reader StoreGeneration after write: %v", err)
	}
	if t1 == t0 {
		t.Fatal("read-only follower store must observe the writer's new generation")
	}
}
