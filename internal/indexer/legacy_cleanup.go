package indexer

import (
	"os"
	"path/filepath"
	"strings"

	"github.com/zzet/gortex/internal/graph"
	"go.uber.org/zap"
)

// cleanupMetadataDeleter es la capacidad opcional del store para borrar
// las filas de frescura/mtimes sin prefijo que dejó la antigua identidad
// single-repo cuando el workspace ya es multi-repo.
type cleanupMetadataDeleter interface {
	DeleteRepoIndexState(repoPrefix string) error
	DeleteFileMtimesForRepo(repoPrefix string) error
}

// CleanupLegacyUnprefixedArtifacts borra las filas de fichero y nodos sin
// prefijo que dejaron las actualizaciones incrementales ejecutadas con el
// Indexer antiguo del repo único después de re-mintearlo con prefijo.
// Se ejecuta una vez en el warmup del daemon, cuando ya se han reconciliado
// todos los repos, para que un reinicio con el binario corregido limpie los
// restos que el arreglo en vivo ya no vuelve a generar. En modo single-repo
// no hace nada porque ahí el prefijo vacío es legítimo.
//
// Devuelve cuántos ficheros sin prefijo obsoletos se expulsaron.
func (mi *MultiIndexer) CleanupLegacyUnprefixedArtifacts() int {
	mi.mu.RLock()
	type repoScope struct {
		prefix string
		root   string
	}
	scopes := make([]repoScope, 0, len(mi.repos))
	for prefix, meta := range mi.repos {
		if prefix == "" || meta == nil {
			continue
		}
		scopes = append(scopes, repoScope{prefix: prefix, root: meta.RootPath})
	}
	mi.mu.RUnlock()
	if len(scopes) < 2 {
		return 0
	}

	store := mi.graph
	if store == nil {
		return 0
	}

	// Indexar por prefijo las rutas relativas y su hash permite emparejar
	// cada fila duplicada sin prefijo con su repo propietario sin tocar los
	// nodos globales sintéticos (module/stdlib/external-call), que sí viven
	// legítimamente bajo el prefijo vacío.
	reader, ok := store.(graph.FileMetaReader)
	if !ok {
		return 0
	}
	prefixed := make(map[string]map[string]string, len(scopes))
	for _, sc := range scopes {
		rows, err := reader.FileMetasForRepo(sc.prefix)
		if err != nil {
			mi.logger.Debug("legacy cleanup: read prefixed file metas failed",
				zap.String("prefix", sc.prefix), zap.Error(err))
			continue
		}
		rel := make(map[string]string, len(rows))
		prefixSlash := sc.prefix + "/"
		for _, row := range rows {
			p := strings.TrimPrefix(strings.ReplaceAll(row.FilePath, "\\", "/"), "./")
			if strings.HasPrefix(p, prefixSlash) {
				p = strings.TrimPrefix(p, prefixSlash)
			}
			if p != "" {
				rel[p] = row.ContentHash
			}
		}
		prefixed[sc.prefix] = rel
	}

	unprefixed, err := reader.FileMetasForRepo("")
	if err != nil {
		mi.logger.Debug("legacy cleanup: read unprefixed file metas failed", zap.Error(err))
		unprefixed = nil
	}

	evicted := 0
	for _, row := range unprefixed {
		rel := strings.TrimPrefix(strings.ReplaceAll(row.FilePath, "\\", "/"), "./")
		if rel == "" {
			continue
		}
		matchesRepo := false
		for _, sc := range scopes {
			hash, exists := prefixed[sc.prefix][rel]
			if !exists {
				continue
			}
			if hash == row.ContentHash || hash == "" || row.ContentHash == "" {
				matchesRepo = true
				break
			}
			if sc.root != "" {
				if _, statErr := os.Stat(filepath.Join(sc.root, filepath.FromSlash(rel))); statErr == nil {
					matchesRepo = true
					break
				}
			}
		}
		if !matchesRepo {
			continue
		}

		nodeIDs := make([]string, 0, 8)
		for _, n := range store.GetFileNodes(row.FilePath) {
			if n != nil && n.ID != "" {
				nodeIDs = append(nodeIDs, n.ID)
			}
		}
		if len(nodeIDs) > 0 {
			if mi.search != nil {
				for _, id := range nodeIDs {
					mi.search.Remove(id)
				}
			}
			if w, ok := store.(interface {
				DeleteCloneShingles(nodeIDs []string) error
			}); ok {
				_ = w.DeleteCloneShingles(nodeIDs)
			}
		}
		if w, ok := store.(graph.RefFactsWriter); ok {
			_ = w.DeleteRefFactsByFiles("", []string{row.FilePath})
		}
		if w, ok := store.(graph.ConstantValueWriter); ok {
			_ = w.DeleteConstantValuesByFiles("", []string{row.FilePath})
		}
		if cs, ok := store.(graph.ContentSearcher); ok {
			_ = cs.WipeContentFile(row.FilePath)
		}
		store.EvictFile(row.FilePath)
		evicted++
	}

	// Borrar también la frescura y los mtimes del prefijo vacío: solo los
	// escribía la identidad single-repo antigua y, si se quedan, siguen
	// aparentando un repo sin prefijo obsoleto para siempre.
	if md, ok := store.(cleanupMetadataDeleter); ok {
		if err := md.DeleteRepoIndexState(""); err != nil {
			mi.logger.Debug("legacy cleanup: delete unprefixed repo index state failed", zap.Error(err))
		}
		if err := md.DeleteFileMtimesForRepo(""); err != nil {
			mi.logger.Debug("legacy cleanup: delete unprefixed file mtimes failed", zap.Error(err))
		}
	}
	return evicted
}
