package mcp

import (
	"os"
	"regexp/syntax"
	"time"

	"github.com/zzet/gortex/internal/astquery"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/search/trigram"
)

// extractRegexLiterals returns the mandatory literal substrings (>= 3 bytes)
// a regexp must contain on every match, used to trigram-pre-filter the
// candidate file set. Mirrors the indexer's extractor (internal/indexer/
// grep.go) so a follower's regex search narrows files the same way. A pattern
// that does not parse yields no literals — safe: the scan falls back to every
// file and the compiled regexp still verifies each line.
func extractRegexLiterals(pattern string) []string {
	reSyn, err := syntax.Parse(pattern, syntax.Perl)
	if err != nil {
		return nil
	}
	var out []string
	var walk func(re *syntax.Regexp)
	walk = func(re *syntax.Regexp) {
		switch re.Op {
		case syntax.OpLiteral:
			if s := string(re.Rune); len(s) >= 3 {
				out = append(out, s)
			}
		case syntax.OpConcat, syntax.OpCapture, syntax.OpPlus:
			for _, sub := range re.Sub {
				walk(sub)
			}
		}
	}
	walk(reSyn)
	return out
}

// followBlobHashes enumerates the follower's servable file set once, returning
// a graph-path → content-hash map and the store's blob reader. ok is false
// when the backend can't serve blobs (pre-blob schema, non-PG store) or has no
// indexed files.
func (s *Server) followBlobHashes() (map[string]string, graph.FileBlobReader, bool) {
	lister, ok := s.graph.(graph.IndexedFileBlobLister)
	if !ok {
		return nil, nil, false
	}
	reader, ok := s.graph.(graph.FileBlobReader)
	if !ok {
		return nil, nil, false
	}
	refs, err := lister.IndexedFileBlobs()
	if err != nil || len(refs) == 0 {
		return nil, nil, false
	}
	hashes := make(map[string]string, len(refs))
	for _, r := range refs {
		if r.FilePath == "" || r.ContentHash == "" {
			continue
		}
		if _, seen := hashes[r.FilePath]; !seen {
			hashes[r.FilePath] = r.ContentHash
		}
	}
	if len(hashes) == 0 {
		return nil, nil, false
	}
	return hashes, reader, true
}

// followSearchRefreshInterval bounds how often a search re-reads the indexed
// file list to pick up what the writer published.
const followSearchRefreshInterval = time.Minute

// blobContentSource adapts the store's file_blobs to trigram.ContentSource.
type blobContentSource struct {
	graph.FileBlobReader
	streamer graph.FileBlobStreamer
}

func (b blobContentSource) ReadContent(hash string) ([]byte, bool) {
	blob, ok := b.GetFileBlobByHash(hash)
	return blob.Body, ok
}

func (b blobContentSource) StreamContent(hashes []string, fn func(string, []byte)) error {
	return b.streamer.StreamFileBlobs(hashes, fn)
}

// followContentSearcher returns the follower's blob-backed searcher, building
// it on the first call and refreshing it with the writer's changes at most once
// per followSearchRefreshInterval. Only the first build blocks callers; a failed
// refresh keeps serving the previous file set. Returns nil when no blobs are
// servable.
func (s *Server) followContentSearcher() *trigram.ContentSearcher {
	s.followSearcherMu.Lock()
	searcher := s.followSearcher
	if searcher != nil {
		stale := time.Since(s.followSearcherAt) >= followSearchRefreshInterval
		if stale {
			s.followSearcherAt = time.Now()
		}
		s.followSearcherMu.Unlock()
		if stale {
			if refs, ok := s.followContentRefs(); ok {
				_ = searcher.Refresh(refs)
			}
		}
		return searcher
	}
	defer s.followSearcherMu.Unlock()

	reader, okReader := s.graph.(graph.FileBlobReader)
	streamer, okStreamer := s.graph.(graph.FileBlobStreamer)
	refs, okRefs := s.followContentRefs()
	if !okReader || !okStreamer || !okRefs {
		return nil
	}
	searcher = trigram.NewContentSearcher(blobContentSource{reader, streamer})
	if err := searcher.Refresh(refs); err != nil {
		return nil
	}
	s.followSearcher, s.followSearcherAt = searcher, time.Now()
	return searcher
}

func (s *Server) followContentRefs() ([]trigram.ContentRef, bool) {
	hashes, _, ok := s.followBlobHashes()
	if !ok {
		return nil, false
	}
	refs := make([]trigram.ContentRef, 0, len(hashes))
	for path, hash := range hashes {
		refs = append(refs, trigram.ContentRef{Path: path, Hash: hash})
	}
	return refs, true
}

// followASTSource returns an astquery.Source that reads a target's bytes from
// the store's file_blobs by graph path — the FileSource seam that lets
// search_ast parse diskless on a follower. Returns nil when no blobs are
// servable, so the caller can fall through to a typed error.
func (s *Server) followASTSource() func(astquery.Target) ([]byte, error) {
	hashes, reader, ok := s.followBlobHashes()
	if !ok {
		return nil
	}
	return func(t astquery.Target) ([]byte, error) {
		hash, ok := hashes[t.GraphPath]
		if !ok {
			return nil, os.ErrNotExist
		}
		blob, found := reader.GetFileBlobByHash(hash)
		if !found {
			return nil, os.ErrNotExist
		}
		return blob.Body, nil
	}
}
