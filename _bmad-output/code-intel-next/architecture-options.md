# Motor de inteligencia de código multi-repo y multi-rama: opciones de arquitectura

Fecha: 2026-12-18. Rama base: `fix/tracking-freshness` (751c2516). Sesión de diseño con Winston (arquitecto), John (PM),
Amelia (dev), Pilar (DBA de PostgreSQL) y Tess (QA).

Estado: **propuesta para debatir con Javier**. No se ha implementado ni medido nada nuevo. Las cifras de "hoy" vienen del
diagnóstico medido (`/mnt/scratch/diag-tracking/DIAGNOSTICO-TRACKING.md`). Las cifras objetivo son metas, no medidas.

Marcas: **[M]** medido · **[L]** leído en el código · **[H]** hipótesis o estimación.

---

## 0. Resumen

- **Recomendación: opción B.** Un núcleo nuevo, direccionado por contenido, que reutiliza tal cual los extractores
  tree-sitter (`internal/parser`, ~74k LOC, funciones puras) y porta el resolver por lenguaje. La superficie MCP se
  reduce a lo que usa el kmcp. El resto de herramientas analíticas se sirve, mientras haga falta, con un adaptador
  acotado a una sola rama.
- **Idea central.** Una rama no es un repo: es un **manifiesto** `ruta → hecho de fichero`.
  - Los hechos de fichero (símbolos, referencias, claves de cita entre ficheros, embeddings) se direccionan por
    `(blob git, ruta, versión del extractor)` y se comparten entre ramas.
  - Las aristas resueltas cuelgan de **unidades de resolución** direccionadas por contenido, que también se comparten.
  - Una rama nueva o un commit escribe solo los hechos nuevos, las unidades de los ficheros afectados y su manifiesto.
- **Los pases globales desaparecen por construcción.**
  - Cada búsqueda del resolver queda registrada como clave de dependencia, al estilo Salsa/Bazel. Así se invalida
    solo lo que dependía de lo cambiado.
  - Los sintetizadores de framework y los contratos pasan a ser **claves de cita** (rendezvous) por fichero que se
    cruzan en SQL, en lugar de recorrer el grafo.
- **El reinicio del escritor no hace nada.** El cambio se detecta con git (`indexed_commit` frente a `HEAD`), no con
  mtimes ni con un recorrido del sistema de ficheros.
- **Redis** se usa para invalidar por pub/sub, para la caché de resultados calientes y para los derivados por versión
  (contratos). Los followers quedan sin estado. PostgreSQL es la única fuente de verdad.
- **Red de seguridad.** El índice canónico de un estado se resume en un hash. La prueba diferencial "incremental =
  desde cero" compara un número.
- **Plazo orientativo [H]:**
  - 9–11 semanas de calendario con workers en paralelo; unas 15–17 semanas-persona.
  - Primer resultado útil (las 6 tools que el kmcp llama a mano, sobre ramas baratas) en unas 4 semanas.
- **Lo que se tira:**
  - SQLite y el backend en memoria;
  - la interfaz `graph.Store` (40 métodos y ~80 interfaces de capacidad);
  - el indexador y los pases globales;
  - overlays y tools de sesión;
  - el zoo de proveedores LLM (salvo el de embeddings);
  - ~70 tools que el kmcp no llama a mano, pendiente de confirmarlo con datos de uso (§5).

---

## 1. Punto de partida: por qué el código actual no llega a los tres objetivos

Hechos leídos en el código [L] y medidos en el diagnóstico [M]:

| Objetivo | Qué lo impide hoy | Dónde |
|---|---|---|
| 1. Rama barata | Cada rama es un repo con su prefijo, y el ID de nodo lleva ese prefijo (`<repo>/<path>::<Sym>`). Solo `file_blobs` se deduplica: una rama con 3 ficheros distintos cuesta lo mismo que indexar desde cero (77,6 s en models-package) [M] | `graph/repo_prefix.go:5-17`; `indexer/multi.go:1556`; diag §2 |
| 1. Rama barata | Sin caché por contenido de parseo ni de embeddings; el hash del blob se calcula después de parsear | `indexer/file_meta.go:44`; `indexer.go:4260,4970` |
| 2. Repo nuevo rápido | Desde el 2.º repo: `INSERT … ON CONFLICT` sobre tablas vivas con todos los índices, y `DELETE … starts_with(from_id,$1)` con seq scan sobre todas las aristas | `store_pg/bulk_load.go:338-430, 408` |
| 2. Repo nuevo rápido | `ReconcileContractEdges` global en track y untrack; `RunGlobalGraphPasses` (implements, overrides, ~45 sintetizadores con firma `Synthesize(g graph.Store)`, cross-repo) | `multi.go:1757, 2802, 849`; `resolver/framework_synth.go:57,193-317` |
| 3. Nunca todo el grafo | Reinicio: recorrido del FS de cada repo y rama (mtimes) y re-armado del enriquecimiento: 607 s ocupado con 6 repos [M] | `cmd/gortex/daemon_state.go:249`; `indexer.go:1100-1125, 7265` |
| 3. Nunca todo el grafo | Por cada guardado: `buildPassIndexes` reconstruye 4 índices del grafo entero; `DetectCrossRepoEdges` recorre todas las aristas en cada evento del watcher; `RunAnalysis` (Leiden, PageRank, HITS) tras cada evento | `resolver/resolver.go:1355,1585`; `cross_repo_edges.go:28`; `mcp/server.go:2414` |
| 3. Follower | El token de generación hace `md5(string_agg(...))` sobre toda la tabla `files` cada 30 s; cualquier cambio reconstruye el trigram con todos los blobs, y durante la reconstrucción conviven dos copias | `store_pg/store_index_state.go:33-38`; `mcp/tools_follow_search.go:131-148`; `follow_cache.go:40-42` |
| Todos | 168 llamadas a `AllNodes()`/`AllEdges()` fuera de tests | `mcp/`, `analysis/`, `resolver/` |

Lo que **sí** se puede aprovechar:
- **Extractores.** `Extract(filePath, src) → {Nodes, Edges, Tree, ConstValues}` es puro y no depende del store
  (`parser/extractor.go:13,115`). Son ~74k LOC con sus tests.
- **Resolución por lenguaje.** Las reglas de imports TS/tsconfig/npm, los paquetes Go, los módulos Python y los
  providers NestJS (`resolver/`, `npm_alias.go`, `tsalias`) son lógica valiosa, aunque el armazón global no lo sea.
- **Partes del modelo PG que funcionan.** `file_blobs` direccionado por contenido, el COPY a tablas UNLOGGED, el lock de
  escritor con `pg_try_advisory_lock` (`store_pg/writer_lock.go:13-98`), FTS y pgvector.
- **Detección de contratos.** El reconocimiento por fichero de rutas HTTP, gRPC, topics y DI (`contracts/`, ~19k LOC).
  Lo que se tira es la reconciliación global.
- **El git-watcher**, que ya calcula diffs entre SHAs (`indexer/git_watcher.go:19-32`).

---

## 2. Opciones comparadas

### Opción A: evolución por fases sobre el código actual

Aplicar G1–G6 del diagnóstico y luego G7 (deduplicación entre ramas) dentro de Gortex:
- G1, G2 y G3: frescura del follower y sellos;
- G4: sellar el enriquecimiento;
- G5: `repo_prefix` en `edges` y particiones;
- G6: caché de embeddings;
- después, acotar sintetizadores y pases por repo, y por último cambiar el modelo de IDs.

| Criterio | Valoración |
|---|---|
| Fiabilidad | **Media-baja.** Cada pase global hay que acotarlo a mano. Son unos 14 focos y 168 llamadas a `AllNodes`/`AllEdges`, y cualquiera que se escape devuelve el coste global sin dar error. G7 obliga a cambiar el ID de nodo, que está en todo el código (notas, memorias, overlays, aristas, contratos, FTS, vectores). Es un cambio transversal sin red. |
| Primer resultado útil | **El más rápido:** G1–G3 en días, G4–G6 en 2–3 semanas. |
| Esfuerzo | G1–G6: unas 3–4 semanas-persona. G7, hecho dentro de esta base: 10–14 semanas-persona [H], con riesgo alto de quedarse a medias. |
| Riesgos | Regresiones silenciosas en la resolución al acotar pases; arrastrar SQLite, memoria, overlays y ~110 tools mientras se reescribe su base; un ID con rama "a medias". |
| Qué se tira | Poco al principio: SQLite y memoria se pueden borrar igual. La deuda estructural se queda. |
| Cumple los objetivos | 2 y 3 a medias. **El 1 solo con G7**, que es de hecho la opción B hecha por dentro y con peores herramientas. |

### Opción B: núcleo nuevo direccionado por contenido, con los extractores reutilizados (recomendada)

Un binario nuevo con cuatro partes:
- escritor, en Go;
- followers sin estado;
- esquema PG nuevo;
- superficie MCP reducida.

Se copian sin cambios `internal/parser` (extractores y gramáticas) y el detector de contratos por fichero. El resolver
se porta por lenguaje sobre una API de búsquedas que registra dependencias. Las tools se reescriben sobre una API de
lectura por vista (`repo-rama`).

| Criterio | Valoración |
|---|---|
| Fiabilidad | **Alta.** Los tres objetivos salen del modelo de datos, no de la disciplina: el trabajo es proporcional a lo que falta en tablas direccionadas por contenido. Además, la prueba diferencial compara hashes canónicos (§4). |
| Primer resultado útil | ~4 semanas: ramas baratas con las 6 tools que el kmcp llama a mano (F1). |
| Esfuerzo | 15–17 semanas-persona hasta el corte, 9–11 de calendario con workers en paralelo [H]. Detalle en §3. |
| Riesgos | (1) Paridad de resolución con Gortex en TS/NestJS. (2) Tools de la cola larga que alguien usa y no sabemos. (3) Rendimiento de las lecturas con el join al manifiesto. (4) Portar sintetizadores de "recorrer el grafo" a "emitir claves". Mitigación en §3 y §4. |
| Qué se tira | `graph.Store` y sus capacidades, `store_sqlite` (~8,7k LOC), backend en memoria, `indexer/` (~24,5k), el armazón global del resolver, overlays, la mayor parte de `mcp/` (~77k de ~110 tools) y los proveedores LLM salvo embeddings. |
| Cumple los objetivos | **Los tres**, por diseño. |

### Opción B′: la B con un adaptador de compatibilidad (variante de transición)

Igual que la B, más un adaptador que implementa `graph.Store` **acotado a una sola vista**: `AllNodes()` devuelve los
nodos de una rama de un repo, no del grafo entero.

- **Uso.** Las tools analíticas de la cola larga (`analyze`, `get_architecture`, `find_clones`, `get_cfg`,
  `taint_paths`…) corren sin reescribirse, con coste proporcional a un repo y calculadas a demanda.
- **Límites.** Las tools que cruzan repos no caben en el adaptador. Se portan de verdad o se quitan.
- **Valoración.** Reduce el riesgo (2) de la opción B sin meter coste global en el camino del escritor. **La
  recomendación es B con B′ como puente**, y retirar el adaptador cuando los datos de uso lo permitan.

### Opción C: adoptar Zoekt/Sourcebot con indexadores SCIP

- **A favor.** Búsqueda de texto excelente, con máscara de ramas por blob. SCIP da referencias precisas cuando hay
  indexador.
- **En contra.** No hay grafo de llamadas entre repos, ni contratos NestJS, ni sintetizadores. Los indexadores SCIP de
  TS y Python necesitan build y dependencias por rama, que es justo el coste que queremos evitar. Tampoco hay Dart.
- **Veredicto.** Se descarta como reemplazo. Sí se toman ideas: la máscara de Zoekt (aquí, el manifiesto) y el formato
  de símbolo de SCIP (aquí, la clave de símbolo).

### Comparativa en una tabla

| | A. Evolución | B. Núcleo nuevo | B + B′ | C. Zoekt/SCIP |
|---|---|---|---|---|
| Rama = coste de su diff | Solo con G7 (incierto) | Sí | Sí | Solo texto |
| Repo nuevo sin coste global | Parcial | Sí (partición nueva y ATTACH) | Sí | Sí |
| Reinicio ≈ 0 | Parcial (sigue el walk) | Sí (git) | Sí | Sí |
| Primer resultado útil | Días (frescura) | ~4 sem | ~4 sem | 2–3 sem (solo texto) |
| Esfuerzo total [H] | 13–18 sem-p | 15–17 sem-p | 16–18 sem-p | 4–6 sem-p, pero pierde el grafo |
| Fiabilidad | Media-baja | Alta | Alta | Alta en texto, nula en grafo |

---

## 3. Recomendación: modelo de datos y funcionamiento

### 3.1 Conceptos

| Concepto | Qué es | Clave |
|---|---|---|
| **Repo** | Un repositorio | `repo_id smallint` |
| **Vista (snapshot)** | Una rama seguida de un repo, con nombre público `<repo>-<rama>` (compatible con el kmcp de hoy) | `snapshot_id`, más `version` monótona |
| **Blob** | Contenido de un fichero | OID de git (ya calculado por git: no hay que hashear) |
| **Hecho de fichero** | Lo que el extractor saca de un blob en una ruta: símbolos, referencias sin resolver y claves de cita | `fact_id` ↔ `(blob_oid, path, extractor_ver)` |
| **Unidad de resolución** | Las aristas salientes resueltas de un hecho en un contexto | `unit_id` ↔ `(fact_id, edges_digest)` |
| **Manifiesto** | `ruta → (fact_id, unit_id)` de una vista | `(snapshot_id, path)` |
| **Clave de dependencia** | Cada búsqueda que hizo el resolver para producir una unidad: nombre, ruta de import, paquete o clave de cita | `(unit_id, dep_key)` |
| **Clave de cita (rendezvous)** | Un hecho que se cruza con otros ficheros por igualdad de clave: ruta HTTP servida o llamada, topic publicado o consumido, provider o inject de DI, servicio gRPC, evento emitido o escuchado, paquete exportado, conjunto de métodos de un interfaz | `(rkind, key)` |

**Por qué la ruta forma parte de la clave del hecho.** Varios extractores usan la ruta: el módulo Python, las rutas por
fichero o el ID local. Incluirla evita auditar 74k LOC buscando dependencias ocultas. El precio es que un fichero movido
se vuelve a parsear, lo cual es raro y barato.

### 3.2 Tablas de PostgreSQL

Todas las tablas grandes llevan `repo_id` en la clave y están **particionadas por LIST(repo_id)**, una partición por
repo, compartida por todas sus ramas.

```text
repos            (repo_id PK, name, url, default_branch, package_names text[], created_at)
snapshots        (snapshot_id PK, repo_id, branch, view_name UNIQUE,      -- 'ave-order-development'
                  commit_sha, version bigint, state, indexed_at,
                  ref_policy)                                             -- política de aristas entre repos (§3.6)
catalog          (singleton: catalog_version bigint)                      -- 1 fila; fallback de invalidación

blobs            (blob_oid PK, size, lang, body bytea /*comprimido*/, text_tsv tsvector?)   -- global, deduplicado
file_facts       (repo_id, fact_id, blob_oid, path, extractor_ver, parse_status,
                  def_digest, export_digest)        PK(repo_id, fact_id), UNIQUE(repo_id, blob_oid, path, extractor_ver)
symbols          (repo_id, fact_id, local_id, kind, name, qual_name, start_line, end_line,
                  signature, doc, text_hash, meta jsonb)   PK(repo_id, fact_id, local_id)
                  -- índices: name (btree + GIN trgm), qual_name, kind; FTS de doc/section_text
refs             (repo_id, fact_id, seq, ref_kind, name, import_path, line, meta)   -- referencias sin resolver
rendezvous       (repo_id, fact_id, rkind, key, local_id, role, meta)   -- índice (rkind, key)

manifest         (repo_id, snapshot_id, path, fact_id, unit_id)   PK(repo_id, snapshot_id, path)
                  -- índices: (repo_id, fact_id), (repo_id, unit_id)
res_units        (repo_id, unit_id, fact_id, edges_digest)        UNIQUE(repo_id, fact_id, edges_digest)
unit_deps        (repo_id, unit_id, dep_key)                      -- índice (repo_id, dep_key)
edges            (repo_id, unit_id, from_local, kind, to_repo_id, to_path, to_local,
                  line, confidence, origin)
                  -- índices: (repo_id, unit_id); (to_repo_id, to_path, to_local) para entrantes

embeddings       (text_hash, model, vec vector(N))   PK(text_hash, model); HNSW   -- global, por contenido
derived          (snapshot_id, kind, snapshot_version, payload)   -- analítica perezosa (comunidades, etc.)
jobs             (job_id, snapshot_id, target_sha, state, timings jsonb)       -- trazabilidad por etapa
```

Claves de diseño:
- **El destino de una arista es una clave de símbolo `(repo, ruta, local_id)`, no una fila.** Si se edita el cuerpo del
  fichero destino sin cambiar sus definiciones, las unidades de quien lo llama siguen valiendo. Las líneas del destino
  se leen del hecho vigente en la vista.
- **Unidades direccionadas por contenido.** Si una rama resuelve un fichero igual que otra, comparten `unit_id` y sus
  aristas. Tres ramas casi iguales ocupan ~1,1 veces una [H].
- **Repo nuevo.**
  1. Crear una tabla suelta con la forma de cada partición.
  2. Cargarla con COPY, sin índices.
  3. Crear índices y la `CHECK (repo_id = X)`.
  4. `ALTER TABLE … ATTACH PARTITION`, sin escaneo gracias al CHECK.

  Coste O(repo), con independencia del resto del grafo (objetivo 2).
- **Untrack de una rama:** borrar su manifiesto y luego el GC de hechos y unidades sin referencias **dentro de la
  partición del repo**.
- **Untrack del repo:** `DETACH PARTITION … CONCURRENTLY` y `DROP`. Se acaba el `DELETE … starts_with` global.
- **El GC de blobs** se hace por referencias desde `file_facts`, con índice, y en segundo plano. No es un anti-join
  global en el camino del track.
- **Número de tablas.** 45–60 repos × ~7 tablas particionadas son ~400 particiones. PG 18 lo maneja bien con poda por
  `repo_id`. Las consultas entre repos (buscar en todos los repos, o callers entrantes) tocan todas las particiones con
  un sondeo de índice en cada una. **Pilar pide medirlo en F1 antes de cerrarlo** (ver §6).

### 3.3 Cómo se indexa: el escritor

Un solo escritor, con el advisory lock actual. Un trabajo es "llevar la vista V del commit A al commit B":

1. **Diff con git.** `git diff --raw A B` da las rutas y los OID nuevos. Si A no existe (vista nueva), se toma el
   manifiesto de la vista base del mismo repo (por ejemplo, `development`) y se hace el diff contra su commit. Una rama
   nueva cuesta así lo de su diff con la base. No hay walk del FS ni mtimes.
2. **Hechos.** Se buscan los `(blob, path, extractor_ver)` que faltan. Solo esos se parsean, en paralelo, y se cargan
   con COPY en `symbols`, `refs` y `rendezvous`. Una rama hermana casi no parsea nada.
3. **Conjunto afectado.** Lo forman:
   - los ficheros cambiados;
   - las unidades de la vista cuyo `unit_deps` contiene alguna clave tocada.

   Las claves tocadas salen de comparar `def_digest`/`export_digest` viejos y nuevos: nombres definidos, rutas
   exportadas y claves de cita añadidas o quitadas. Es una consulta indexada con semi-join al manifiesto.
4. **Resolución.** Se resuelve solo el conjunto afectado. El resolver consulta tablas de búsqueda de la vista (nombre →
   definiciones, ruta → exports, paquete → repo) a través de una API que **anota cada clave consultada**. La unidad
   resultante se deduplica por `(fact_id, edges_digest)`.
5. **Publicación.** En una transacción: actualizar las filas cambiadas del manifiesto, subir `snapshots.version` y
   `catalog_version`, y `NOTIFY`. Después de confirmar: `PUBLISH` en Redis.
6. **Derivados.** Embeddings de los `text_hash` nuevos, en lotes y en segundo plano. La analítica de vista
   (comunidades, procesos) se calcula a demanda y se guarda en `derived` por versión.

**Reinicio.** Para cada vista, comparar `commit_sha` con el HEAD del checkout. Si son iguales, no se hace nada. No hay
pases globales que re-armar porque no existen (objetivo 3).

**Sintetizadores de framework y contratos.** Cada uno se reparte en dos partes:
- **Emisión por fichero** en el extractor. Por ejemplo, `rendezvous(http_route, "GET /orders/:id")` en el controlador
  NestJS y `rendezvous(http_client, "GET /orders/:id")` en el cliente; o `di_provide(OrdersService)` y
  `di_inject(OrdersService)`.
- **Cruce por clave**: o un join SQL en lectura, o una arista materializada cuya unidad depende de la clave.

Sustituye a `ReconcileContractEdges` y a los ~45 `Synthesize(g graph.Store)`. Solo se portan los que importan para
TS/NestJS, Python, Go y Dart: unos 20 (lista en `framework_synth.go:193-317`) y solo con evidencia de uso.

**`InferImplements` en Go**, por tipado estructural, también se hace con claves de cita:
- cada interfaz emite `iface_method(name/arity)`;
- cada tipo emite sus métodos;
- se cruzan por clave, acotado a los métodos que cambian.

**Enriquecimiento semántico** (LSP, SCIP, goanalysis, tstypes): **fuera del camino del escritor en v1**. Si las pruebas
de paridad muestran que hace falta precisión de tipos en TS, se añade como trabajo asíncrono por vista y commit que
produce una capa de aristas `origin=precise`, sin bloquear nunca.

### 3.4 Cómo se lee una rama: el follower

- **Símbolos de la vista V.** Se cruzan con su manifiesto:

  ```sql
  symbols s JOIN manifest m ON (m.repo_id, m.fact_id) = (s.repo_id, s.fact_id) AND m.snapshot_id = $V
  ```

- **Aristas salientes de un símbolo** en V: `manifest(V, path).unit_id → edges WHERE unit_id = … AND from_local = …`.
- **Entrantes (callers)** de `(repo, path, local)`: `edges WHERE to_* = …` con semi-join a las unidades del manifiesto
  de las vistas que se están leyendo (§3.6).
- **Contratos y entre repos:** join en `rendezvous` por `(rkind, key)`, filtrado por los manifiestos de las vistas
  visibles.
- **Texto (`search_text`).** Hay dos caminos, y es una de las preguntas abiertas:
  - **PG primero (recomendado por Pilar y Amelia):** índice GIN trigram sobre el texto de los blobs, deduplicado entre
    ramas y filtrado por el manifiesto. Es transaccional, nunca se reconstruye y no consume RAM del follower.
  - **Shards en Redis (alternativa de Winston):** un shard trigram por `(repo, conjunto de blobs)` que construye el
    escritor; los followers lo cargan perezosamente, con LRU y tope de memoria. Solo se adopta si la opción PG no da la
    latencia en F4.
- **Compatibilidad de nombres.** `view_name = <repo>-<rama>` se mantiene, igual que los IDs públicos
  `<view>/<path>::<Sym>`. El kmcp no cambia: su `governance` ya asume `<repo>/<path>` (`governance/tools.py:250-264`).

### 3.5 Papel de Redis

| Uso | Clave o canal | Detalle |
|---|---|---|
| Invalidación | canal `ci:{graph}:invalidate`, mensaje `{snapshot_id, version, paths_changed}` | El escritor publica tras confirmar. El follower descarta lo cacheado de esa vista. **Fallback sin Redis:** leer `catalog.catalog_version` (una fila) cada 5 s. Nunca un hash de toda `files` |
| Resultados calientes | `ci:{graph}:res:{tool}:{args_hash}:{versions_hash}` con TTL y `allkeys-lru` | La clave lleva las versiones de las vistas leídas, así que nunca devuelve datos viejos; invalidar es solo higiene |
| Derivados por versión | `ci:{graph}:contracts:{snapshot}:{version}`, `…:outline:…` | Registro de contratos y resúmenes; se construyen una vez y los comparten todos los followers |
| Shards trigram (solo si se elige esa opción) | `ci:{graph}:tri:{repo}:{blobset_hash}` | Ver §3.4 |
| Mantenimiento | el marcador actual del kmcp | Se mantiene |

Los followers quedan sin disco, con RAM acotada (objetivo < 400 MB) y sin construcciones globales.

### 3.6 IDs y aristas entre repos y ramas

- **Clave interna del símbolo:** `(repo_id, path, local_id)`, sin rama. Una función que existe en `development` y en
  `master` es la misma clave, así que una nota anclada a ella vale en las dos.
- **ID público:** `<view>/<path>::<local_id>`. Se traduce a clave interna más vista. Los anclajes viejos de notas y
  memorias siguen resolviendo porque el formato no cambia.
- **El `local_id` deja de depender de la línea.**
  - Hoy, las sobrecargas (`_L<line>`) y los miembros de objetos TS (`name@<line>`) cambian de ID al moverse una línea
    (`languages/helpers_id.go:29`).
  - Propuesta: un ordinal estable por nombre dentro del fichero (`name#2`) y la firma como desempate.
  - Afecta a TS, Dart y Kotlin. **Cambia IDs respecto a Gortex**: ver la migración en §3.7.
- **Aristas entre repos.** El destino es `(repo, path, local)`, y la vista se elige al leer con `snapshots.ref_policy`.
  Por defecto, la vista del mismo nombre de rama si existe y, si no, la rama por defecto del repo destino. Así una
  rama `feature-x` de dos repos se ve enlazada. **Pregunta abierta para Javier.**

### 3.7 Migración y corte

- **No hay migración de datos.** El índice nuevo se construye de cero en un esquema PG nuevo. Coste estimado [H]: la
  suma de los parseos, ~5–10 min para 45 repos con paralelismo, porque desaparece el 60–65 % de escritura en tablas
  vivas.
- **Sombra.** El nuevo motor corre en paralelo sobre el mismo checkout del workspace, con otro esquema. Un comparador
  de respuestas (§4, nivel L5) contrasta las tools clave entre Gortex y el motor nuevo.
- **Corte por grafo** en el registro del kmcp (`pg_schema` más la imagen). Vuelta atrás = volver a apuntar al esquema
  viejo.
- **Notas y memorias:** un script de re-anclaje traduce los IDs `_L<line>`/`@<line>` al nuevo `local_id` con el último
  índice de Gortex.

---

## 4. Estrategia de pruebas rápidas

### 4.1 Índice canónico y hash

Cualquier vista se vuelca en forma canónica:
- `(path, blob_oid)` del manifiesto;
- símbolos `(path, local_id, kind, signature)`;
- aristas `(from path/local, kind, to repo/path/local)`.

Todo ordenado y con un hash final. **Dos índices del mismo estado son iguales si y solo si sus hashes son iguales.**
Cuando difieren, el volcado ordenado da el diff exacto.

### 4.2 Niveles

| Nivel | Qué prueba | Cómo | Cuándo | Duración objetivo |
|---|---|---|---|---|
| L0 Unidad | Cada paso: diff git → conjunto, digests, registro de deps, deduplicación de unidades, ATTACH/DETACH | `go test` con PG efímero (testcontainers) | Cada commit | < 2 min |
| L1 Extractores | Golden por lenguaje; se reutilizan los tests actuales de `internal/parser` | `go test ./internal/parser/...` | Cada commit | < 3 min |
| L2 Diferencial sintético | Repos de fixtures con guiones de commits que cubren los casos difíciles: renombrar, mover un símbolo de fichero, borrar una definición usada, añadir otra con el mismo nombre, cambiar un export TS, `index.ts` reexportando, `__init__.py`, paquete Go partido, `part of` en Dart, ruta NestJS cambiada, rama creada, rama rebasada | Tras cada paso: hash incremental = hash desde cero | Cada PR | < 5 min |
| L3 Diferencial con historia real | Reproducir los últimos 200 commits de 5–6 repos del corpus en 2 ramas, con checkpoints cada 10 commits (incremental frente a cero) | Job en artoo o nixrog | Nocturno o bajo demanda | 20–40 min |
| L4 Escala | ~45 repos × 1–3 ramas en PG en contenedor. Mide la curva tiempo de track frente al tamaño del grafo, el coste de una rama frente a su diff, el trabajo tras reiniciar, la RSS del follower y la latencia p95 de 10 tools | Script de banco con salida JSON y gráfica | Semanal o por fase, **solo con el "sí" de Javier** y respetando el límite de escritura del scratch (un trabajo grande a la vez) | 1–2 h |
| L5 Paridad con Gortex | Las ~30 tools del nivel 1 (§5) con un conjunto de consultas grabadas (preferiblemente sacadas de logs reales del kmcp), contra Gortex y contra el motor nuevo; se diffean las respuestas normalizadas | Comparador que da un informe de diferencias clasificadas (mejor, peor, igual) | Antes de cada corte | 15–30 min |

**Corpus** (de `~/src/albatros`, nunca `power-sync-template`):

| Lenguaje | Repos |
|---|---|
| TS/NestJS | `ave-order` (210/677 ficheros según la rama), `ave-backoffice` (7.990), `ave-models-package` (1.511) |
| Dart/Flutter | `csm-ave-app` (3.269) |
| Python | `ave-integrator-py` |
| Go | `ave-infrastructure-go`, `ave-models-go` |

El corpus de escala L4 se completa con el resto de repos de Albatros, con copias por rama hasta ~45 vistas.

**Qué se automatiza:**
- L0, L1 y L2 en cada PR.
- L3 nocturno en artoo o nixrog, con `worker-host.sh`.
- L4 y L5 se lanzan con un script y dejan un informe JSON con los números de §3 de cada fase.

---

## 5. Qué se elimina y qué debe seguir existiendo

### 5.1 Se elimina

- **`store_sqlite`** (~8,7k LOC) y su uso auxiliar:
  - enumerar tools (`mcp/registered_tools.go:30`);
  - `init` (`cmd/gortex/init.go:443`);
  - `repos_cmd.go:169`.
- **Backend en memoria como store**, y `graph.New()` como grafo de trabajo durante el indexado
  (`indexer.go:2385,2936`).
- **`graph.Store`** (40 métodos) y las ~80 interfaces de capacidad. La nueva API de lectura es por vista y
  explícita: no hay `AllNodes` global.
- **Indexador por mtimes y walk**, `ReconcileAll`, el janitor horario, `MaybeSeedPendingEnrich`,
  `RunGlobalGraphPasses`, `ReconcileContractEdges`, `DetectCrossRepoEdges` por evento y `RunAnalysis` por evento.
- **Overlays y tools de sesión.** El kmcp ya las deniega (`middleware/follower_capabilities.py:41-52`): `overlay_*`,
  `compare_with_overlay`, `ctx_*`, `nav`, `head_results`, `grep_results`, `set_planning_mode`, `subscribe_*`.
- **Tools de árbol de trabajo**, también denegadas: `review`, `review_pack`, `detect_changes`.
- **Proveedores LLM y `ask`.** El kmcp no expone `ask`. Se queda solo el proveedor de embeddings.
- **Presets** (`core`, `full`, `readonly`, `hide`) y el diferido con `tools_search`. Hay un solo conjunto de tools,
  pequeño, y el follower es siempre de solo lectura.
- **Ramas "re-minteadas"** y prefijos `@tag` de worktree.

### 5.2 Lo que el kmcp consume hoy

Origen: `origin/development` de albatros-intelligence, leído con `git show`, sin tocar su árbol.

**Contrato de proceso y HTTP (debe seguir existiendo, aunque cambie el nombre del binario):**
- `<bin> daemon start --follow --backend postgres --http-addr … [--pg-dsn …] [--pg-schema …]`, en primer plano
  (`knowledge/core/gortex_manager.py:160-179`).
- `<bin> daemon status` con salida `clave valor`. Exige `state` que empiece por `ready` y `mode` que empiece por
  `follow`, y lee `freshness` (`:319-331, 466-515`).
- `<bin> version --short` (`:482-503`), que se compara con `gortex_version` del registro.
- `<bin> daemon stop` (`knowledge/entrypoint.sh:25-26`).
- Variables de entorno: `GORTEX_FOLLOW_MAX_LAG`, `GOMEMLIMIT`, `GORTEX_DAEMON_SOCKET`/`PIDFILE`,
  `GORTEX_DAEMON_HTTP_TOKEN`. Se aceptan como alias si cambia el nombre.
- `GET /healthz`: 200 si está bien, 503 con `body.cause`. `/mcp` en Streamable HTTP con Bearer.
- `search_path` con un esquema `ext` para `vector` y `pg_trgm`.

**Tools llamadas a mano por el kmcp (nivel 0: obligatorias y con el mismo esquema):**
- `tools/list`. Se le saca una huella con SHA-256 de nombre e `inputSchema`/`outputSchema`; si no coincide, el grafo
  se marca `upgrading` (`provider.py:73-83, 380-423`).
- `list_repos`, cada 300 s. Acepta `structuredContent.repos` como lista de strings o de `{name}`
  (`provider.py:429-451, 637-659`).
- `read_file {path | path+repo}` → `content`, `etag`, `served_from`/`source_origin`.
- `get_symbol_source {id | id+repo}` → `source`.
- `find_files {glob, repo, limit}`.
- `search_symbols {query, kind:"doc", repo, limit}` → `file_path`, `name`, `section`, `start_line`. Requiere búsqueda
  en el texto de la prosa.
- Fan-out, que debe aceptar `repo:`: `search_text`, `search_symbols`, `search_ast`, `find_usages`, `find_files`
  (`provider.py:64-70`).

**Tools expuestas a los agentes.** El kmcp re-expone **todo** lo que lista el follower, salvo su denylist
(`follower_capabilities.py:30-54`). Hoy son ~110 `code_intelligence_*`. Propuesta de niveles, **pendiente de datos de
uso reales** (pregunta abierta 1):

| Nivel | Tools | Implementación |
|---|---|---|
| **1. Nativas** (~30) | `list_repos`, `workspace_info`, `index_health`, `graph_stats`, `read_file`, `find_files`, `get_file_summary`, `get_repo_outline`, `search_symbols`, `search_text`, `search_ast`, `get_symbol`, `get_symbol_source`, `batch_symbols`, `find_declaration`, `find_usages`, `get_callers`, `get_call_chain`, `get_dependencies`, `get_dependents`, `find_implementations`, `get_class_hierarchy`, `contracts`, `api_impact`, `compare_branches`, `smart_context`, `get_editing_context`, `explain_change_impact`, `verify_change`, `symbols_for_ranges` | Sobre la API por vista; entran en L5 |
| **2. Por adaptador B′** (~25) | `analyze`, `get_architecture`, `get_communities`, `get_cluster`, `get_processes`, `get_coupling_metrics`, `find_clones`, `get_untested_symbols`, `get_test_targets`, `get_cfg`, `taint_paths`, `trace_path`, `flow_between`, `walk_graph`, `graph_query`, `find_overrides`, `find_import_path`, `context_closure`, `diff_context`, `change_contract`, `check_guards`, `run_inspections`/`list_inspections`, `get_churn_rate`, `get_symbol_history`, `find_co_changing_symbols` | Una vista y a demanda, con resultado guardado en `derived`. Las de historia git chocan con el clone superficial del kmcp (K3) |
| **3. Candidatas a quitar** (~55) | `notebook_*`, `generate_wiki`/`generate_docs`/`generate_skill`, `agent_registry`, `audit_agent_config`, `check_onboarding_performed`, `gortex_wakeup`, `plan_turn`, `prefetch_context`, `workflow`, `tool_profile`, `proxy_status`, `lint_file`, `get_code_actions`, `get_diagnostics`, `preview_edit`, `simulate_chain`, `get_edit_plan`, herramientas de PR (`list_prs`, `pr_risk`, `triage_prs`, `conflicts_prs`, `suggest_reviewers`, `pr_review_context`, `critique_review`, `suggested_review_questions`, `get_pr_impact`), `replay_episode`, `export_graph`/`export_context`, `suggest_pattern`, `suggest_queries`, `why`, `winnow_symbols`, `verify_citation`, `get_knowledge_gaps`, `get_surprising_connections`, `graph_completion_search`, `list_scopes`, `query_project`, `get_active_project`, `sibling_diff_context`, `check_references`, `get_extraction_candidates`, `search_artifacts`/`get_artifact` (en el follower siempre vacías), `audit_health` | No se portan salvo que los datos de uso digan lo contrario |
| **Por decidir** | `query_notes`, `query_memories`, `surface_memories` | Dependen de dónde vivan notas y memorias en el modelo nuevo (pregunta abierta 6) |

---

## 6. Plan por fases con hitos medibles

Cada fase entrega algo usable y tiene su prueba de aceptación. Las duraciones son de calendario con workers en paralelo
[H]. Ninguna fase de escala se lanza sin el "sí" de Javier.

| Fase | Entrega | Aceptación (números objetivo) | Duración |
|---|---|---|---|
| **F0. Línea base y arnés** | Volcado canónico y hash; fixtures L2; script de banco L4 que mide **Gortex de hoy** con el mismo corpus (línea base); grabador de consultas para L5 | El banco reproduce las cifras del diagnóstico (±20 %); L2 corre en < 5 min | 1 sem |
| **F1. Hechos, manifiesto y vistas** | Esquema PG particionado; escritor con diff git; extractores reutilizados; repo nuevo por ATTACH; follower con las **tools de nivel 0** (`list_repos`, `read_file`, `get_symbol_source`, `find_files`, `search_symbols` incluido `kind:doc`, `search_text` sobre PG) y el contrato de proceso del kmcp | 2.ª rama de models-package (3 ficheros de diff): **< 3 s** (hoy 77,6 s). Track de backoffice: **≤ 100 s** (hoy 251 s). Track de un repo con 40 repos ya cargados: **±10 %** frente a grafo vacío. Reinicio con 45 vistas: **0 ficheros parseados, < 10 s**. Untrack de repo: **< 2 s**. L2 verde (sin aristas aún) | 3 sem |
| **F2. Resolución incremental** | API de búsquedas con registro de dependencias; unidades de resolución; resolver portado para TS (imports, tsconfig y alias npm), Python, Go y Dart; tools de llamadas y dependencias | **L2 y L3 al 100 %** (hash incremental = hash desde cero en 200 commits × 5 repos). Commit típico (≤ 10 ficheros): **p95 < 3 s** en el escritor. Paridad L5 de `find_usages`/`get_callers` frente a Gortex: **≥ 95 %** de coincidencia, con las diferencias explicadas | 4 sem |
| **F3. Claves de cita** | Contratos HTTP, gRPC y topics; DI NestJS; eventos; paquetes entre repos; implements de Go; los ~20 sintetizadores con uso; `contracts`, `api_impact` y aristas entre repos | Contratos del corpus iguales a los de Gortex (diff explicado). **Cero pases globales** en el profiler durante un track. Track con 45 repos cargados igual que con grafo vacío (±10 %) | 3 sem |
| **F4. Followers y Redis** | Invalidación por pub/sub con fallback a `catalog_version`; caché de resultados; derivados por versión; decisión trigram PG o Redis con datos; RSS acotada | Commit visible en el follower: **p95 < 5 s**. RSS del follower con 45 repos: **< 400 MB**. `search_text` con `repo:`: **p95 < 500 ms**. Cero reconstrucciones completas | 2 sem |
| **F5. Cola larga y corte** | Embeddings por `text_hash`; adaptador B′ con las tools de nivel 2; re-anclaje de notas y memorias; ejecución en sombra; corte por grafo en el registro del kmcp | Rama nueva no re-embebe (**0 llamadas** a la API de embeddings con 3 ficheros de diff). Informe L5 sin regresiones "peor" sin aceptar. Vuelta atrás probada | 2–3 sem |

Total orientativo: **15–16 semanas de calendario en serie, o 9–11 con F2, F3 y la cola larga en paralelo por
workers**. Amelia lo considera optimista para F2, por la paridad TS/NestJS.

**Mientras tanto, producción.** John propone no dejar al kmcp de producción con fallos conocidos durante 2–3 meses:
- en Gortex: solo G1 + G2 + G3, horas de trabajo y sin rediseño;
- en el kmcp: K1 + K4 + K5.

No es seguir el fork: es mantener vivo lo que hay hasta el corte. **Decisión de Javier** (pregunta 2).

---

## 7. Nombre

| Nombre | Por qué | Pega |
|---|---|---|
| **Arbor** | Árbol de ramas; corto y fácil de teclear | Hay librerías con ese nombre (no en nuestro dominio) |
| **Graft** | "Injerto": una rama se injerta sobre otra compartiendo lo común | Suena a "graph" y puede confundir |
| **Strata** | Capas apiladas: hechos, unidades y vistas | Genérico |
| **Manifold** | Muchas vistas sobre un mismo contenido | Largo; colisiona con otros productos |
| **Tallo** | "Tallo" en español: de él salen las ramas; único en el ecosistema | Menos claro para quien no hable español |

Recomendación de la mesa: **Arbor** (Winston y John). Tess y Amelia prefieren **Tallo**, porque es único y no choca con
nada al buscar en logs.

---

## 8. Preguntas abiertas para Javier

1. **Datos de uso de tools.** ¿Hay logs o telemetría del kmcp con las llamadas `code_intelligence_*` por tool en los
   últimos 30 días? Decide el nivel de cada tool en §5.2 y, con ello, cuánto adaptador B′ hace falta.
2. **Producción mientras tanto.** ¿Se aplican G1–G3 en Gortex y K1, K4 y K5 en el kmcp como mantenimiento hasta el
   corte, o se acepta convivir con los fallos conocidos?
3. **Aristas entre repos y ramas.** Un caller en `ave-order-feature-x` hacia `ave-models-package`: ¿se resuelve contra
   la rama del mismo nombre si existe y, si no, contra `development`? ¿O siempre contra `development`?
4. **Rama base.** ¿Es siempre `development` la base contra la que se calcula el diff de una rama nueva, o la rama por
   defecto de cada repo?
5. **Enriquecimiento semántico.** ¿Se puede vivir en v1 sin LSP/tstypes/goanalysis, con la resolución sintáctica y las
   claves de cita? Se decidirá con la paridad de L5 en F2.
6. **Notas y memorias.** ¿Dónde viven hoy en producción (disco del escritor, PG)? ¿Las usa algún agente vía kmcp? Si
   no, ¿se quitan o pasan a una tabla PG anclada a la clave de símbolo sin rama?
7. **`search_text`.** ¿GIN trigram en PG (recomendado) o shards en Redis? Si es Redis: ¿cuánta memoria hay disponible
   en el Redis de producción?
8. **Historia git.** El clone superficial (K3) rompe `get_churn_rate`, `get_symbol_history` y `co_change`. ¿Se
   mantienen esas tools, y por tanto clones con historia, o se quitan?
9. **Precisión frente a frescura.** ¿Aceptas que `list_repos` muestre `commit_sha` y `version` de la vista como única
   verdad, sin "freshness" estimada?
10. **Nombre.** ¿Arbor, Tallo u otro?
11. **Escala de prueba.** ¿Autorizas L4 en artoo, con PG en contenedor, el scratch con límite de escritura y un solo
    trabajo grande a la vez, cuando llegue F1?
