package mcp

import (
	"errors"
	"fmt"
	"os"
	"regexp/syntax"
	"strings"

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

// blobFileSource is the blob-backed trigram.FileSource used by a diskless
// follower: it maps a forward-slash graph path to the content hash captured
// at build time and reads the byte-exact blob from the store. A path with no
// captured hash (or a missing blob) reads as os.ErrNotExist, so the file is
// left unindexed / unscanned exactly like an unreadable disk file.
type blobFileSource struct {
	reader graph.FileBlobReader
	hashes map[string]string // graph path -> content_hash
}

// ReadFile returns the indexed bytes for rel via its content hash.
func (b blobFileSource) ReadFile(rel string) ([]byte, error) {
	hash, ok := b.hashes[rel]
	if !ok {
		return nil, os.ErrNotExist
	}
	blob, found := b.reader.GetFileBlobByHash(hash)
	if !found {
		return nil, os.ErrNotExist
	}
	return blob.Body, nil
}

var errFollowNoBlobs = errors.New("follow: no indexed file blobs in the store")

// indexedFileGraphPath convierte la ruta relativa guardada en files al path
// del grafo. Si el fichero no lleva el prefijo de su repo lo anteponemos, para
// que dos repos con la misma ruta relativa no se pisen en el mapa de blobs.
func indexedFileGraphPath(r graph.IndexedFileRef) string {
	p := strings.ReplaceAll(r.FilePath, "\\", "/")
	if p == "" {
		return ""
	}
	prefix := strings.Trim(r.RepoPrefix, "/")
	if prefix != "" && p != prefix && !strings.HasPrefix(p, prefix+"/") {
		p = prefix + "/" + p
	}
	return p
}

func (s *Server) followBlobHashes() (map[string]string, graph.FileBlobReader, error) {
	lister, ok := s.graph.(graph.IndexedFileBlobLister)
	if !ok {
		return nil, nil, errFollowNoBlobs
	}
	reader, ok := s.graph.(graph.FileBlobReader)
	if !ok {
		return nil, nil, errFollowNoBlobs
	}
	refs, err := lister.IndexedFileBlobs()
	if err != nil {
		return nil, nil, err
	}
	if len(refs) == 0 {
		return nil, nil, errFollowNoBlobs
	}
	hashes := make(map[string]string, len(refs))
	for _, r := range refs {
		graphPath := indexedFileGraphPath(r)
		if graphPath == "" || r.ContentHash == "" {
			continue
		}
		if _, seen := hashes[graphPath]; !seen {
			hashes[graphPath] = r.ContentHash
		}
	}
	if len(hashes) == 0 {
		return nil, nil, errFollowNoBlobs
	}
	return hashes, reader, nil
}

// followGenerationToken consulta el token del store si el backend lo soporta;
// los backends sin generación (o sin grafo) devuelven token vacío y no
// invalidan la caché.
func (s *Server) followGenerationToken() (string, error) {
	if s.graph == nil {
		return "", nil
	}
	if r, ok := s.graph.(graph.StoreGenerationReader); ok {
		return r.StoreGeneration()
	}
	return "", nil
}

// buildFollowTrigramSearcher construye el índice trigram a partir de los blobs
// del store. Devuelve error si no hay blobs servibles o si el build falla, para
// que followCache conserve el snapshot anterior y reintente.
func (s *Server) buildFollowTrigramSearcher() (*trigram.Searcher, error) {
	hashes, reader, err := s.followBlobHashes()
	if err != nil {
		return nil, err
	}
	paths := make([]string, 0, len(hashes))
	for p := range hashes {
		paths = append(paths, p)
	}
	searcher := trigram.BuildFromSource(blobFileSource{reader: reader, hashes: hashes}, paths)
	if searcher == nil {
		return nil, fmt.Errorf("follow: trigram build returned nil")
	}
	return searcher, nil
}

func (s *Server) followTrigramSearcher() *trigram.Searcher {
	// La caché vigila la generación del store y reconstruye el índice cuando el
	// escritor publica cambios, sirviendo mientras tanto el índice anterior.
	return s.followSearcherCache.get(
		s.followGenerationToken,
		s.buildFollowTrigramSearcher,
		followRefreshInterval(),
	)
}

// followASTSource returns an astquery.Source that reads a target's bytes from
// the store's file_blobs by graph path — the FileSource seam that lets
// search_ast parse diskless on a follower. Returns nil when no blobs are
// servable, so the caller can fall through to a typed error.
func (s *Server) followASTSource() func(astquery.Target) ([]byte, error) {
	hashes, reader, err := s.followBlobHashes()
	if err != nil {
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
