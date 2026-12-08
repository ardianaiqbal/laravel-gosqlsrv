package laravel_test

import (
	"math"
	"net/url"
	"slices"
	"testing"

	laravel "go.laravel.com"
	"go.laravel.com/config"
	"go.laravel.com/db"
	"go.laravel.com/laraveltest"
	"go.laravel.com/model"
	"go.laravel.com/pagination"
	"go.laravel.com/routing"
	"go.laravel.com/web"
)

type pagedPost struct {
	ID    int64  `json:"id"`
	Title string `json:"title"`
}

func (pagedPost) TableName() string { return "apptest_posts" }

func pagedPostRoutes(route *routing.Router, _ *config.Config) {
	route.Get("/posts", func(r *web.Request) *web.Response {
		posts, err := model.Query[pagedPost]().OrderBy("id").Paginate(r.Context(), r.Page(2))
		if err != nil {
			return web.Fail(err)
		}
		return web.JSON(posts.WithQueryString())
	})
	route.Get("/archive", func(r *web.Request) *web.Response {
		posts, err := db.Table("apptest_posts").OrderByDesc("id").SimplePaginate[pagedPost](r.Context(), r.PageNamed("archive", 2))
		if err != nil {
			return web.Fail(err)
		}
		return web.JSON(posts)
	})
	route.Get("/feed", func(r *web.Request) *web.Response {
		posts, err := model.Query[pagedPost]().Latest("id").CursorPaginate(r.Context(), r.Page(2))
		if err != nil {
			return web.Fail(err)
		}
		return web.JSON(posts)
	})
}

func TestPaginatorsRespondInLaravelsJSONShape(t *testing.T) {
	eachDatabase(t, func(t *testing.T, cfg *config.Config, conn *db.DB) {
		id := "integer primary key autoincrement"
		switch conn.Dialect() {
		case db.Postgres:
			id = "bigserial primary key"
		case db.MySQL, db.MariaDB:
			id = "bigint unsigned auto_increment primary key"
		case db.SQLServer:
			id = "bigint identity(1,1) primary key"
		}
		for _, statement := range []string{
			"drop table if exists apptest_posts",
			"create table apptest_posts (id " + id + ", title varchar(255) not null)",
			"insert into apptest_posts (title) values ('One'), ('Two'), ('Three'), ('Four'), ('Five')",
		} {
			if _, err := conn.Exec(t.Context(), statement); err != nil {
				t.Fatalf("%s: %v", statement, err)
			}
		}
		client := laraveltest.New(t, laravel.Options{Config: cfg, Drivers: databaseDrivers, Routes: laravel.Routes{API: pagedPostRoutes}})

		client.Get("/api/posts?page=2&search=t%20o").AssertOK().AssertJSON(map[string]any{
			"current_page":   2,
			"data":           []any{map[string]any{"id": 3, "title": "Three"}, map[string]any{"id": 4, "title": "Four"}},
			"first_page_url": "http://example.com/api/posts?search=t+o&page=1",
			"from":           3,
			"last_page":      3,
			"last_page_url":  "http://example.com/api/posts?search=t+o&page=3",
			"links": []any{
				map[string]any{"url": "http://example.com/api/posts?search=t+o&page=1", "label": "&laquo; Previous", "page": 1, "active": false},
				map[string]any{"url": "http://example.com/api/posts?search=t+o&page=1", "label": "1", "page": 1, "active": false},
				map[string]any{"url": "http://example.com/api/posts?search=t+o&page=2", "label": "2", "page": 2, "active": true},
				map[string]any{"url": "http://example.com/api/posts?search=t+o&page=3", "label": "3", "page": 3, "active": false},
				map[string]any{"url": "http://example.com/api/posts?search=t+o&page=3", "label": "Next &raquo;", "page": 3, "active": false},
			},
			"next_page_url": "http://example.com/api/posts?search=t+o&page=3",
			"path":          "http://example.com/api/posts",
			"per_page":      2,
			"prev_page_url": "http://example.com/api/posts?search=t+o&page=1",
			"to":            4,
			"total":         5,
		})
		// A page that isn't a number is page 1.
		client.Get("/api/posts?page=two").AssertJSONPath("current_page", 1).AssertJSONPath("from", 1)

		client.Get("/api/archive?archive=3").AssertOK().AssertJSON(map[string]any{
			"current_page":     3,
			"current_page_url": "http://example.com/api/archive?archive=3",
			"data":             []any{map[string]any{"id": 1, "title": "One"}},
			"first_page_url":   "http://example.com/api/archive?archive=1",
			"from":             5,
			"next_page_url":    nil,
			"path":             "http://example.com/api/archive",
			"per_page":         2,
			"prev_page_url":    "http://example.com/api/archive?archive=2",
			"to":               5,
		})

		// A client follows each page's next_page_url, and its cursor reads
		// the page after.
		var feed []string
		next := "/api/feed"
		type feedPage struct {
			Data []pagedPost `json:"data"`
			Next *string     `json:"next_page_url"`
		}
		for next != "" {
			page := client.Get(next).AssertOK().JSON[feedPage]()
			for _, post := range page.Data {
				feed = append(feed, post.Title)
			}
			next = ""
			if page.Next != nil {
				next = *page.Next
			}
			if len(feed) > 5 {
				t.Fatalf("the feed doesn't end: %v", feed)
			}
		}
		if want := []string{"Five", "Four", "Three", "Two", "One"}; !slices.Equal(feed, want) {
			t.Errorf("the feed reads %v, want %v", feed, want)
		}

		// A cursor that doesn't parse, or holds a value the ordered column
		// can't compare with, reads the first page.
		for _, cursor := range []string{
			"not a cursor",
			pagination.Cursor{Values: map[string]any{"apptest_posts.id": "abc"}}.String(),
			pagination.Cursor{Values: map[string]any{"apptest_posts.id": uint64(math.MaxUint64)}}.String(),
		} {
			client.Get("/api/feed?cursor="+url.QueryEscape(cursor)).AssertOK().
				AssertJSONPath("data", []any{map[string]any{"id": 5, "title": "Five"}, map[string]any{"id": 4, "title": "Four"}}).
				AssertJSONPath("prev_page_url", nil)
		}
	})
}
