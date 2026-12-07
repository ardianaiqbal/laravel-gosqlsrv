package search

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"strings"

	"go.laravel.com/db"
)

// Embedder turns text into embeddings, the vectors that semantic and hybrid
// searches compare. Set laravel.Options.SearchEmbedder to one that calls your
// embedding provider:
//
//	type Embedder struct{ Client *openai.Client }
//
//	func (e Embedder) Embed(ctx context.Context, texts []string) ([]db.Vector, error) {
//		// Ask the provider for one embedding of each text...
//	}
//
// Laravel embeds a searchable model's text when it syncs the model, and a
// search's terms when the search runs. An Embedder is safe for concurrent use.
type Embedder interface {
	// Embed returns one embedding for each of texts, in order, each with
	// the dimensions the model's SearchEmbeddingDimensions returns. Laravel
	// passes at most 100 texts at a time.
	Embed(ctx context.Context, texts []string) ([]db.Vector, error)
}

const (
	// embedBatch is how many texts Laravel embeds at once.
	embedBatch = 100
	// defaultMinSimilarity is a semantic search's least similarity without
	// MinSimilarity.
	defaultMinSimilarity = 0.4
	// fusedHits is how many of the text matches and of the semantic
	// matches a hybrid search fuses, and so how many matches it has at most.
	fusedHits = 1000
	// rankConstant damps reciprocal rank fusion, so the first few ranks
	// don't outweigh the rest.
	rankConstant = 60
)

// Semantic makes the search rank the models by meaning, through their
// embeddings' similarity to the terms' embedding, most similar first,
// and returns a new Builder. A semantic search doesn't match the text fields,
// so "pasta recipes" finds a post titled "How I make carbonara":
//
//	posts, err := search.Query[models.Post](q).Semantic().MinSimilarity(0.5).Limit(10).Get(r)
//
// The model needs a SearchEmbeddingDimensions method, and the application an
// [Embedder] in laravel.Options.SearchEmbedder. On the database engine, the
// matches are the models whose similarity is at least
// [Builder.MinSimilarity], 0.4 by default. The search's terminals return an
// error when it also has an order, because similarity is the order.
func (b *Builder[T]) Semantic() *Builder[T] {
	c := *b
	c.mode = SemanticSearch

	return &c
}

// Hybrid makes the search rank the models by both their text and their
// meaning, and returns a new Builder. The models that both rankings place
// high come first, and each ranking counts as [Builder.Weights] says:
//
//	posts, err := search.Query[models.Post](q).Hybrid().Weights(1, 2).Paginate(r, r.Page(15))
//
// It needs what [Builder.Semantic] needs, and its terminals return an error
// when it also has an order. The database engine fuses the first 1,000 text
// matches and the first 1,000 semantic matches, so a hybrid search there has
// at most 1,000 matches, and an engine that keeps an index fuses the
// rankings itself.
func (b *Builder[T]) Hybrid() *Builder[T] {
	c := *b
	c.mode = HybridSearch

	return &c
}

// MinSimilarity sets the least cosine similarity, from 0 to 1, of a semantic
// search's matches, or of a hybrid search's semantic matches, and returns a
// new Builder. It's 0.4 by default on the database engine, and an engine
// that keeps an index applies its own threshold without it. The search's
// terminals return an error when the search isn't semantic or hybrid.
func (b *Builder[T]) MinSimilarity(similarity float64) *Builder[T] {
	c := *b
	c.minSimilarity = &similarity

	return &c
}

// Weights sets how much a hybrid search's text ranking and semantic ranking
// count, each a positive number, and returns a new Builder. Both count as 1
// by default, so Weights(1, 2) counts the semantic ranking twice as much. The
// search's terminals return an error when the search isn't hybrid.
func (b *Builder[T]) Weights(text, semantic float64) *Builder[T] {
	c := *b
	c.weights = &[2]float64{text, semantic}

	return &c
}

// checkMode returns an error unless the search's mode, orders, similarity,
// and weights agree, and the model and application can run a semantic or
// hybrid search.
func (b *Builder[T]) checkMode(s *Searcher, ix *index, dialect db.Dialect) error {
	name := [...]string{"text", "semantic", "hybrid"}[b.mode]
	var errs []error
	if b.mode == TextSearch {
		if b.minSimilarity != nil {
			errs = append(errs, fmt.Errorf("search: MinSimilarity sets the least similarity of a semantic or hybrid search, but the search of `%s` is a text search; call Semantic or Hybrid, or remove MinSimilarity", ix.Model))
		}
		if b.weights != nil {
			errs = append(errs, fmt.Errorf("search: Weights weighs a hybrid search's text and semantic rankings, but the search of `%s` is a text search; call Hybrid, or remove Weights", ix.Model))
		}
		return errors.Join(errs...)
	}

	if strings.TrimSpace(b.terms) == "" {
		errs = append(errs, fmt.Errorf("search: a %s search of `%s` compares the meaning of its terms, so it needs terms; run a text search when the terms are empty", name, ix.Model))
	}
	if len(b.orders) > 0 {
		errs = append(errs, fmt.Errorf("search: a %s search of `%s` ranks its matches by similarity, so it can't also order them by `%s`; remove OrderBy, Latest, or Oldest, or search with text alone", name, ix.Model, b.orders[0].Column))
	}
	if b.minSimilarity != nil && (*b.minSimilarity < 0 || *b.minSimilarity > 1) {
		errs = append(errs, fmt.Errorf("search: MinSimilarity takes a cosine similarity from 0 to 1, but the search of `%s` passed %v", ix.Model, *b.minSimilarity))
	}
	if b.weights != nil {
		if b.mode != HybridSearch {
			errs = append(errs, fmt.Errorf("search: Weights weighs a hybrid search's text and semantic rankings, but the search of `%s` is a semantic search; call Hybrid in place of Semantic, or remove Weights", ix.Model))
		} else if b.weights[0] <= 0 || b.weights[1] <= 0 {
			errs = append(errs, fmt.Errorf("search: Weights takes positive weights, but the search of `%s` passed %v and %v", ix.Model, b.weights[0], b.weights[1]))
		}
	}
	// An engine that keeps an index may embed a model that Laravel doesn't
	// itself, and says so when it can't.
	if !ix.embeds() && s.engine == nil {
		errs = append(errs, fmt.Errorf("search: a %s search of `%s` compares embeddings, but Laravel doesn't embed `%[2]s`; give it a SearchEmbeddingDimensions method that returns your embedding model's dimensions, such as func (%s) SearchEmbeddingDimensions() int { return 1536 }, and add a vector column called embedding to its table", name, ix.Model, ix.Model.Name()))
	}
	if _, discards := s.engine.(Discard); s.cfg.Embedder == nil && !discards && (s.engine == nil || ix.embeds()) {
		errs = append(errs, s.noEmbedder(ix, name+" search"))
	}
	if s.engine == nil && dialect != db.Postgres && dialect != db.MariaDB {
		database := map[db.Dialect]string{db.SQLite: "SQLite", db.MySQL: "MySQL", db.SQLServer: "SQL Server"}[dialect]
		errs = append(errs, fmt.Errorf("search: the `database` engine runs a %s search of `%s` on PostgreSQL with pgvector and on MariaDB 11.7 or later, but the database is %s; use one of them, or set SEARCH_ENGINE to an engine that keeps an index", name, ix.Model, database))
	}

	return errors.Join(errs...)
}

// noEmbedder is the error of a search or sync of ix that needs embeddings,
// as what describes, when the application has no embedder.
func (s *Searcher) noEmbedder(ix *index, what string) error {
	return fmt.Errorf("search: a %s of `%s` needs embeddings, and the application has no embedder; set laravel.Options.SearchEmbedder to a search.Embedder that calls your embedding provider", what, ix.Model)
}

// similarity returns the search's least similarity.
func (b *Builder[T]) similarity() float64 {
	if b.minSimilarity == nil {
		return defaultMinSimilarity
	}

	return *b.minSimilarity
}

// weighed returns the hybrid search's text and semantic weights.
func (b *Builder[T]) weighed() (float64, float64) {
	if b.weights == nil {
		return 1, 1
	}

	return b.weights[0], b.weights[1]
}

// vector returns the embedding of the search's terms, or nil for a text
// search, for a model that Laravel doesn't embed, whose engine embeds the
// terms itself, and on the discard engine, which finds nothing.
func (b *Builder[T]) vector(ctx context.Context, s *Searcher, ix *index) (db.Vector, error) {
	if _, discards := s.engine.(Discard); b.mode == TextSearch || !ix.embeds() || discards {
		return nil, nil
	}
	vectors, err := s.embed(ctx, ix, []string{b.terms})
	if err != nil {
		return nil, err
	}

	return vectors[0], nil
}

// embed returns the embeddings of texts from the application's embedder, at
// most embedBatch at a time, and checks that there's one with ix's
// dimensions for each text.
func (s *Searcher) embed(ctx context.Context, ix *index, texts []string) ([]db.Vector, error) {
	if s.cfg.Embedder == nil {
		return nil, s.noEmbedder(ix, "sync")
	}
	all := make([]db.Vector, 0, len(texts))
	for batch := range slices.Chunk(texts, embedBatch) {
		vectors, err := s.cfg.Embedder.Embed(ctx, batch)
		if err != nil {
			return nil, fmt.Errorf("search: embedding %d texts for `%s`: %w", len(batch), ix.Model, err)
		}
		if len(vectors) != len(batch) {
			return nil, fmt.Errorf("search: the embedder returned %d embeddings for %d texts of `%s`; return one embedding for each text, in order", len(vectors), len(batch), ix.Model)
		}
		for _, v := range vectors {
			if len(v) != ix.Dimensions {
				return nil, fmt.Errorf("search: the embedder returned an embedding of %d dimensions for `%s`, whose SearchEmbeddingDimensions returns %d; return the dimensions your embedding model returns", len(v), ix.Model, ix.Dimensions)
			}
		}
		all = append(all, vectors...)
	}

	return all, nil
}

// semantic returns the database engine's semantic search: a query of the
// keys of the rows SearchIndexed keeps whose embedding is at least the
// search's least similarity to vector, with the search's filters, most
// similar first, and then the key, newest first. The model doesn't map its
// table's embedding column, so the search queries the table's rows, and
// loads the models of the keys it reads.
func (b *Builder[T]) semantic(ix *index, vector db.Vector) *db.Query {
	return b.filtered(ix).Select(ix.Key.Column).WhereVectorSimilarTo(ix.table+"."+EmbeddingColumn, vector, b.similarity()).OrderByDesc(ix.keyColumn())
}

// hybrid returns the keys of the database engine's hybrid search, best match
// first: the first fusedHits text matches and the first fusedHits semantic
// matches, fused by their weighted reciprocal ranks, at most fusedHits.
func (b *Builder[T]) hybrid(ctx context.Context, ix *index, vector db.Vector) ([]any, error) {
	text, err := ix.keys(ctx, b.database(ctx, ix).Limit(fusedHits).Select(ix.Key.Column))
	if err != nil {
		return nil, err
	}
	semantic, err := ix.keys(ctx, b.semantic(ix, vector).Limit(fusedHits))
	if err != nil {
		return nil, err
	}
	textWeight, semanticWeight := b.weighed()

	return fuse(text, semantic, textWeight, semanticWeight), nil
}

// keys returns the keys that q, a query of the index's key column, reads,
// in its order.
func (ix *index) keys(ctx context.Context, q *db.Query) ([]any, error) {
	keys := reflect.New(reflect.SliceOf(ix.Key.goType))
	if err := q.GetInto(ctx, keys.Interface()); err != nil {
		return nil, err
	}
	all := make([]any, keys.Elem().Len())
	for i := range all {
		all[i] = keys.Elem().Index(i).Interface()
	}

	return all, nil
}

// fuse returns the keys of a hybrid search's text and semantic rankings,
// each best first, by weighted reciprocal rank fusion: each ranking gives the
// key at rank r, counting from 1, weight / (60 + r), and the keys with the
// highest sums come first, with ties newest key first. It fuses the first
// fusedHits of each ranking, and keeps at most fusedHits.
func fuse(text, semantic []any, textWeight, semanticWeight float64) []any {
	scores := map[string]float64{}
	var keys []any
	for _, r := range []struct {
		keys   []any
		weight float64
	}{{text, textWeight}, {semantic, semanticWeight}} {
		seen := map[string]bool{}
		for rank, key := range r.keys[:min(len(r.keys), fusedHits)] {
			k := keyString(key)
			if seen[k] {
				continue
			}
			seen[k] = true
			if _, ok := scores[k]; !ok {
				keys = append(keys, key)
			}
			scores[k] += r.weight / float64(rankConstant+rank+1)
		}
	}
	slices.SortStableFunc(keys, func(a, b any) int {
		return cmp.Or(cmp.Compare(scores[keyString(b)], scores[keyString(a)]), compareKeys(b, a))
	})

	return keys[:min(len(keys), fusedHits)]
}

// compareKeys orders two keys of one model: integers by value, and other keys
// by their text.
func compareKeys(a, b any) int {
	switch x := value(a).(type) {
	case int64:
		if y, ok := value(b).(int64); ok {
			return cmp.Compare(x, y)
		}
	case uint64:
		if y, ok := value(b).(uint64); ok {
			return cmp.Compare(x, y)
		}
	}

	return strings.Compare(keyString(a), keyString(b))
}

// embedRows embeds the rows that a sync read, whose documents are
// documents, and sets each embedding in the row's document, or on the
// database engine stores it in the row's embedding column with a query,
// which dispatches no model events. A row without text to embed has no
// embedding in its document, and NULL in its column.
func (s *Searcher) embedRows(ctx context.Context, ix *index, rows reflect.Value, documents []Document) error {
	var texts []string
	var embedded []int
	for i := range documents {
		documents[i].Values[EmbeddingColumn] = nil
		if text := ix.embeddingText(rows.Index(i), documents[i]); strings.TrimSpace(text) != "" {
			texts = append(texts, text)
			embedded = append(embedded, i)
		}
	}
	if len(texts) > 0 {
		vectors, err := s.embed(ctx, ix, texts)
		if err != nil {
			return err
		}
		for j, i := range embedded {
			documents[i].Values[EmbeddingColumn] = vectors[j]
		}
	}
	if s.engine != nil {
		return nil
	}
	// A row without text stores NULL, so it loses the embedding of the
	// text it had.
	for _, d := range documents {
		if _, err := db.Table(ix.table).Where(ix.Key.Column, "=", d.Key).Update(ctx, db.Values{EmbeddingColumn: d.Values[EmbeddingColumn]}); err != nil {
			return fmt.Errorf("search: storing the embedding of `%s` %v: %w", ix.Model, d.Key, err)
		}
	}

	return nil
}

// embeddingText returns the text to embed for the model m, whose document is
// d: what its SearchEmbeddingInput returns, or else the document's text
// fields, joined with blank lines.
func (ix *index) embeddingText(m reflect.Value, d Document) string {
	if ix.embeddingInput {
		receiver := reflect.New(ix.Model)
		receiver.Elem().Set(m)
		return receiver.MethodByName("SearchEmbeddingInput").Call(nil)[0].String()
	}
	var parts []string
	for _, f := range ix.Text() {
		if text, ok := d.Values[f.Column].(string); ok && strings.TrimSpace(text) != "" {
			parts = append(parts, text)
		}
	}

	return strings.Join(parts, "\n\n")
}
