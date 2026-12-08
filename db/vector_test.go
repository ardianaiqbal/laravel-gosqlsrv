package db_test

import (
	"slices"
	"strings"
	"testing"

	"go.laravel.com/db"
)

func TestVectorSearchesFindTheNearestRowsByDirection(t *testing.T) {
	eachDatabase(t, func(t *testing.T, conn *db.DB) {
		ctx := conn.Context(t.Context())
		if d := conn.Dialect(); d == db.SQLite || d == db.MySQL || d == db.SQLServer {
			if err := conn.Schema().EnsureVectorExtension(ctx); err == nil || !strings.Contains(err.Error(), "not "+d.String()) {
				t.Errorf("EnsureVectorExtension returned %v, want an error naming %s", err, d)
			}
			err := conn.Schema().Create(ctx, "dbtest_documents", func(table *db.Blueprint) { table.Vector("embedding", 3) })
			if err == nil || !strings.Contains(err.Error(), "not "+d.String()) {
				t.Errorf("a vector column was created with %v, want an error naming %s", err, d)
			}
			_, err = db.Table("users").On(conn).WhereVectorSimilarTo("embedding", db.Vector{1, 0, 0}, 0.5).Count(ctx)
			if err == nil || !strings.Contains(err.Error(), "not "+d.String()) {
				t.Errorf("a vector search ran with %v, want an error naming %s", err, d)
			}
			return
		}

		if err := conn.Schema().EnsureVectorExtension(ctx); err != nil {
			t.Fatal(err)
		}
		create(t, conn, "dbtest_documents", func(table *db.Blueprint) {
			table.ID()
			table.String("title")
			table.Vector("embedding", 3).Index()
			table.Vector("draft", 3).Nullable()
		})
		documents := db.Table("dbtest_documents").On(conn)
		err := documents.Insert(ctx,
			db.Values{"title": "north", "embedding": db.Vector{1, 0, 0}, "draft": db.Vector(nil)},
			db.Values{"title": "northeast", "embedding": db.Vector{0.75, 0.25, 0}, "draft": db.Vector(nil)},
			db.Values{"title": "east", "embedding": db.Vector{0, 1, 0}, "draft": db.Vector(nil)},
			db.Values{"title": "south", "embedding": db.Vector{-1, 0, 0}, "draft": db.Vector(nil)},
		)
		if err != nil {
			t.Fatal(err)
		}

		titles := func(q *db.Query) []string {
			t.Helper()
			titles, err := q.Pluck[string](ctx, "title")
			if err != nil {
				t.Fatal(err)
			}
			return titles
		}

		// A longer embedding in the same direction is just as similar, so
		// these compare cosines, not distances in space. northeast's
		// similarity to north is 0.949.
		if got := titles(documents.WhereVectorSimilarTo("embedding", db.Vector{2, 0, 0}, 0.94)); !slices.Equal(got, []string{"north", "northeast"}) {
			t.Errorf("similar at 0.94 = %v, want [north northeast]", got)
		}
		if got := titles(documents.WhereVectorSimilarTo("embedding", []float32{2, 0, 0}, 0.95)); !slices.Equal(got, []string{"north"}) {
			t.Errorf("similar at 0.95 = %v, want [north]", got)
		}
		if got := titles(documents.OrderByVectorDistance("embedding", db.Vector{0, 3, 0}).Limit(2)); !slices.Equal(got, []string{"east", "northeast"}) {
			t.Errorf("nearest to east = %v, want [east northeast]", got)
		}

		if _, err := documents.Where("title", "=", "east").Update(ctx, db.Values{"draft": db.Vector{0, 0, 0.25}}); err != nil {
			t.Fatal(err)
		}
		type document struct {
			Title     string
			Embedding db.Vector
			Draft     db.Vector
		}
		read, err := documents.OrderBy("id").Get[document](ctx)
		if err != nil {
			t.Fatal(err)
		}
		if !slices.Equal(read[1].Embedding, db.Vector{0.75, 0.25, 0}) || read[1].Draft != nil {
			t.Errorf("northeast read back as %v and draft %v, want [0.75 0.25 0] and nil", read[1].Embedding, read[1].Draft)
		}
		if !slices.Equal(read[2].Draft, db.Vector{0, 0, 0.25}) {
			t.Errorf("east's updated draft read back as %v, want [0 0 0.25]", read[2].Draft)
		}
		if got := titles(documents.Where("title", "<>", "northeast").OrderByVectorDistance("embedding", read[1].Embedding).Limit(1)); !slices.Equal(got, []string{"north"}) {
			t.Errorf("nearest to a vector read back = %v, want [north]", got)
		}

		index := "dbtest_documents_embedding_vectorindex"
		if has, err := conn.Schema().HasIndex(ctx, "dbtest_documents", index); err != nil || !has {
			t.Errorf("HasIndex(%s) = %v, %v, want true", index, has, err)
		}
		if err := conn.Schema().Alter(ctx, "dbtest_documents", func(table *db.Blueprint) { table.DropVectorIndex(index) }); err != nil {
			t.Fatal(err)
		}
		if has, err := conn.Schema().HasIndex(ctx, "dbtest_documents", index); err != nil || has {
			t.Errorf("HasIndex(%s) after DropVectorIndex = %v, %v, want false", index, has, err)
		}
	})
}
