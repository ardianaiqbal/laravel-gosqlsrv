package factory_test

import (
	"context"
	"errors"
	"os"
	"strings"
	"testing"
	"time"

	"go.laravel.com/db"
	"go.laravel.com/db/mysql"
	"go.laravel.com/db/postgres"
	"go.laravel.com/db/sqlite"
	"go.laravel.com/db/sqlserver"
	"go.laravel.com/factory"
	"go.laravel.com/model"
)

type User struct {
	ID        int64
	Name      string
	Email     string
	CreatedAt time.Time
	UpdatedAt time.Time

	Posts []Post `model:"has_many"`
}

func (User) TableName() string { return "factorytest_users" }

type Post struct {
	ID        int64
	UserID    int64
	Title     string
	CreatedAt time.Time
	UpdatedAt time.Time

	User     *User     `model:"belongs_to"`
	Comments []Comment `model:"has_many"`
	Tags     []Tag     `model:"belongs_to_many,table=factorytest_post_tag,parent_column=post_id,related_column=tag_id"`
	Notes    []Note    `model:"morph_many,name=notable"`
}

func (Post) TableName() string { return "factorytest_posts" }

type Comment struct {
	ID     int64
	PostID int64
	UserID int64
	Body   string

	Post *Post `model:"belongs_to"`
	User *User `model:"belongs_to"`
}

func (Comment) TableName() string { return "factorytest_comments" }

type Tag struct {
	ID   int64
	Name string
}

func (Tag) TableName() string { return "factorytest_tags" }

var (
	users = factory.New(func(fake *factory.Faker) User {
		return User{Name: fake.Name(), Email: fake.Unique().Email()}
	})
	posts = factory.New(func(fake *factory.Faker) Post {
		return Post{Title: fake.Sentence()}
	}).For("user", users)
	comments = factory.New(func(fake *factory.Faker) Comment {
		return Comment{Body: fake.Sentence()}
	}).For("post", posts).For("user", users)
	tags = factory.New(func(fake *factory.Faker) Tag {
		return Tag{Name: fake.Unique().Word()}
	})
)

// each runs test on SQLite in memory, and on PostgreSQL and MySQL when
// LARAVEL_TEST_POSTGRES_URL and LARAVEL_TEST_MYSQL_URL are set, with empty
// tables for the blog's models.
func each(t *testing.T, test func(t *testing.T, conn *db.DB, fake *factory.Faker)) {
	for _, u := range []struct{ name, url string }{
		{"sqlite", "sqlite::memory:"},
		{"postgres", os.Getenv("LARAVEL_TEST_POSTGRES_URL")},
		{"mysql", os.Getenv("LARAVEL_TEST_MYSQL_URL")},
		{"sqlserver", os.Getenv("LARAVEL_TEST_SQLSERVER_URL")},
	} {
		t.Run(u.name, func(t *testing.T) {
			if u.url == "" {
				t.Skip("no database URL is set")
			}
			conn, err := db.Open(db.Config{URL: u.url, MaxConnections: 1}, postgres.Driver, mysql.Driver, sqlite.Driver, sqlserver.Driver)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = conn.Close() })

			ctx := conn.Context(t.Context())
			schema := conn.Schema()
			for _, table := range []string{"factorytest_post_tag", "factorytest_tags", "factorytest_comments", "factorytest_posts", "factorytest_users"} {
				if err := schema.DropIfExists(ctx, table); err != nil {
					t.Fatal(err)
				}
			}
			for table, define := range map[string]func(table *db.Blueprint){
				"factorytest_users": func(table *db.Blueprint) {
					table.ID()
					table.String("name")
					table.String("email").Unique()
					table.Timestamps()
				},
				"factorytest_posts": func(table *db.Blueprint) {
					table.ID()
					table.ForeignID("user_id")
					table.String("title")
					table.Timestamps()
				},
				"factorytest_comments": func(table *db.Blueprint) {
					table.ID()
					table.ForeignID("post_id")
					table.ForeignID("user_id")
					table.String("body")
				},
				"factorytest_tags": func(table *db.Blueprint) {
					table.ID()
					table.String("name").Unique()
				},
				"factorytest_post_tag": func(table *db.Blueprint) {
					table.ForeignID("post_id")
					table.ForeignID("tag_id")
					table.Boolean("pinned").Default(false)
				},
			} {
				if err := schema.Create(ctx, table, define); err != nil {
					t.Fatal(err)
				}
			}

			test(t, conn, &factory.Faker{Seed: 1})
		})
	}
}

func count(t *testing.T, conn *db.DB, table string) int {
	t.Helper()

	n, err := db.Table(table).On(conn).Count(t.Context())
	if err != nil {
		t.Fatal(err)
	}

	return n
}

func TestForGivesEachModelAParent(t *testing.T) {
	each(t, func(t *testing.T, conn *db.DB, fake *factory.Faker) {
		ctx := factory.WithFaker(conn.Context(t.Context()), fake)

		created, err := posts.CreateMany(ctx, 3)
		if err != nil {
			t.Fatal(err)
		}
		if n := count(t, conn, "factorytest_users"); n != 3 {
			t.Fatalf("three posts created %d users, want a user of each post's own", n)
		}
		for _, post := range created {
			if post.UserID == 0 || post.User == nil || post.User.ID != post.UserID {
				t.Fatalf("a post is %+v, want its user's ID and the user in its User field", post)
			}
		}
		if created[0].UserID == created[1].UserID {
			t.Errorf("two posts share user %d, want one each", created[0].UserID)
		}

		// A model that exists creates no user, and a state that sets the
		// foreign key skips the For.
		owner := *created[0].User
		mine, err := posts.For("user", &owner).CreateMany(ctx, 2)
		if err != nil || mine[1].UserID != owner.ID || mine[1].User.Name != owner.Name {
			t.Fatalf("For with a user returned %+v (%v), want the posts on user %d", mine, err, owner.ID)
		}
		if _, err := posts.Create(ctx, func(p *Post) { p.UserID = owner.ID }); err != nil {
			t.Fatal(err)
		}
		if n := count(t, conn, "factorytest_users"); n != 3 {
			t.Errorf("after three posts for an existing user there are %d users, want 3", n)
		}
	})
}

func TestHasCreatesNestedChildren(t *testing.T) {
	each(t, func(t *testing.T, conn *db.DB, fake *factory.Faker) {
		writers := users.Has("posts", 2, posts.Has("comments", 3, comments))

		created, err := writers.CreateMany(factory.WithFaker(conn.Context(t.Context()), fake), 2)
		if err != nil {
			t.Fatal(err)
		}
		for _, user := range created {
			if len(user.Posts) != 2 {
				t.Fatalf("a user holds %d posts, want 2", len(user.Posts))
			}
			for _, post := range user.Posts {
				if post.UserID != user.ID || post.User == nil || post.User.ID != user.ID || len(post.Comments) != 3 {
					t.Fatalf("a post is %+v, want it on its user %d with 3 comments", post, user.ID)
				}
				for _, comment := range post.Comments {
					if comment.PostID != post.ID {
						t.Fatalf("a comment is %+v, want it on post %d", comment, post.ID)
					}
				}
			}
		}
		// The posts' For skips its user, and the comments' For skips its
		// post, since Has sets those keys, but each comment gets an author.
		if got := []int{count(t, conn, "factorytest_users"), count(t, conn, "factorytest_posts"), count(t, conn, "factorytest_comments")}; got[0] != 2+12 || got[1] != 4 || got[2] != 12 {
			t.Errorf("there are %v users, posts, and comments, want [14 4 12]", got)
		}
	})
}

func TestHasLinksBelongsToManyChildrenWithTheirJoinRows(t *testing.T) {
	each(t, func(t *testing.T, conn *db.DB, fake *factory.Faker) {
		ctx := factory.WithFaker(conn.Context(t.Context()), fake)
		owner, err := users.Create(ctx)
		if err != nil {
			t.Fatal(err)
		}

		pinned := func(i int) db.Values { return db.Values{"pinned": i == 0} }
		post, err := posts.For("user", owner).HasWith("tags", 2, tags, pinned).Create(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if len(post.Tags) != 2 {
			t.Fatalf("the post holds tags %+v, want 2", post.Tags)
		}
		flags, err := db.Table("factorytest_post_tag").On(conn).Where("post_id", "=", post.ID).OrderBy("tag_id").Pluck[bool](ctx, "pinned")
		if err != nil || len(flags) != 2 || !flags[0] || flags[1] {
			t.Errorf("the post's join rows are pinned %v (%v), want [true false]", flags, err)
		}

		shared, err := tags.CreateMany(ctx, 2)
		if err != nil {
			t.Fatal(err)
		}
		tagged, err := posts.For("user", owner).Attach("tags", shared[0].ID, shared[1].ID).CreateMany(ctx, 3)
		if err != nil {
			t.Fatal(err)
		}
		if len(tagged[2].Tags) != 2 || count(t, conn, "factorytest_post_tag") != 2+6 || count(t, conn, "factorytest_tags") != 4 {
			t.Errorf("Attach left the last post with %+v, want the two shared tags", tagged[2].Tags)
		}
	})
}

func TestRecycleReachesTheParentsOfParents(t *testing.T) {
	each(t, func(t *testing.T, conn *db.DB, fake *factory.Faker) {
		ctx := factory.WithFaker(conn.Context(t.Context()), fake)
		user, err := users.Create(ctx)
		if err != nil {
			t.Fatal(err)
		}

		created, err := comments.Recycle(user).CreateMany(ctx, 3)
		if err != nil {
			t.Fatal(err)
		}
		if n := count(t, conn, "factorytest_users"); n != 1 {
			t.Errorf("recycling the user left %d users, want only it", n)
		}
		for _, comment := range created {
			if comment.UserID != user.ID || comment.Post.UserID != user.ID {
				t.Fatalf("a comment is %+v on post %+v, want both by user %d", comment, comment.Post, user.ID)
			}
		}

		// Recycle takes a slice, and picks a model of the parent's type.
		more, err := users.CreateMany(ctx, 2)
		if err != nil {
			t.Fatal(err)
		}
		recycled, err := posts.Recycle(more).CreateMany(ctx, 4)
		if err != nil {
			t.Fatal(err)
		}
		for _, post := range recycled {
			if post.UserID != more[0].ID && post.UserID != more[1].ID {
				t.Fatalf("a post belongs to user %d, want one of the recycled users", post.UserID)
			}
		}
		if n := count(t, conn, "factorytest_users"); n != 3 {
			t.Errorf("there are %d users, want 3", n)
		}
	})
}

func TestAfterCreatingSeesTheChildrenAndRollsBackOnError(t *testing.T) {
	each(t, func(t *testing.T, conn *db.DB, fake *factory.Faker) {
		ctx := factory.WithFaker(conn.Context(t.Context()), fake)
		var seen []int
		counting := users.Has("posts", 2, posts).AfterCreating(func(ctx context.Context, user *User) error {
			seen = append(seen, len(user.Posts))
			return model.Update(ctx, user, db.Values{"name": "Has posts"})
		})

		user, err := counting.Create(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if len(seen) != 1 || seen[0] != 2 || user.Name != "Has posts" {
			t.Errorf("the callback saw %v posts and left the name %q, want [2] and its update", seen, user.Name)
		}

		failure := errors.New("no room")
		failing := counting.AfterCreating(func(context.Context, *User) error { return failure })
		if _, err := failing.CreateMany(ctx, 2); !errors.Is(err, failure) {
			t.Fatalf("CreateMany with a failing callback returned %v, want its error", err)
		}
		if users, posts := count(t, conn, "factorytest_users"), count(t, conn, "factorytest_posts"); users != 1 || posts != 2 {
			t.Errorf("after the failed create there are %d users and %d posts, want the first create's 1 and 2", users, posts)
		}
	})
}

func TestAFailedChildRollsBackTheWholeCreate(t *testing.T) {
	each(t, func(t *testing.T, conn *db.DB, fake *factory.Faker) {
		sameName := tags.State(func(_ *factory.Faker, tag *Tag) { tag.Name = "go" })

		_, err := posts.Has("tags", 2, sameName).Create(factory.WithFaker(conn.Context(t.Context()), fake))
		if !db.IsUniqueViolation(err) {
			t.Fatalf("two tags with one name returned %v, want a unique violation", err)
		}
		for _, table := range []string{"factorytest_users", "factorytest_posts", "factorytest_tags", "factorytest_post_tag"} {
			if n := count(t, conn, table); n != 0 {
				t.Errorf("%s has %d rows after the failed create, want 0", table, n)
			}
		}
	})
}

func TestInsertManyWritesRowsWithParentsThatExist(t *testing.T) {
	each(t, func(t *testing.T, conn *db.DB, fake *factory.Faker) {
		ctx := factory.WithFaker(conn.Context(t.Context()), fake)
		post, err := posts.Create(ctx)
		if err != nil {
			t.Fatal(err)
		}
		author := *post.User

		if err := comments.Recycle(author, post).InsertMany(ctx, 12_000); err != nil {
			t.Fatal(err)
		}
		if n, err := db.Table("factorytest_comments").On(conn).Where("post_id", "=", post.ID).Where("user_id", "=", author.ID).Count(ctx); err != nil || n != 12_000 {
			t.Errorf("%d comments (%v) are on the recycled post by its author, want 12,000 in more than one statement", n, err)
		}

		if err := comments.InsertMany(ctx, 2); err == nil || !strings.Contains(err.Error(), "Recycle") {
			t.Errorf("InsertMany with a For it can't fill returned %v, want an error that says to recycle", err)
		}
		if err := users.Has("posts", 1, posts).InsertMany(ctx, 1); err == nil {
			t.Error("InsertMany with a Has returned no error")
		}
		if n := count(t, conn, "factorytest_comments"); n != 12_000 {
			t.Errorf("the failed InsertMany calls left %d comments, want 12,000", n)
		}
	})
}

func TestSequenceCountsFromZeroInEachCall(t *testing.T) {
	each(t, func(t *testing.T, conn *db.DB, fake *factory.Faker) {
		numbered := users.Sequence(func(_ *factory.Faker, user *User, i int) { user.Name = []string{"Taylor", "Abigail", "Nuno"}[i%3] })

		for range 2 {
			created, err := numbered.CreateMany(factory.WithFaker(conn.Context(t.Context()), fake), 2)
			if err != nil {
				t.Fatal(err)
			}
			if created[0].Name != "Taylor" || created[1].Name != "Abigail" {
				t.Errorf("a call's users are named %q and %q, want Taylor and Abigail", created[0].Name, created[1].Name)
			}
		}
	})
}

func TestMakeCreatesNoParents(t *testing.T) {
	fake := &factory.Faker{}

	if post := posts.Make(factory.WithFaker(t.Context(), fake)); post.UserID != 0 || post.User != nil {
		t.Errorf("Make returned %+v, want no user, since it writes nothing", post)
	}
	owner := User{ID: 42, Name: "Taylor"}
	if post := posts.For("user", owner).Make(factory.WithFaker(t.Context(), fake)); post.UserID != 42 || post.User.Name != "Taylor" {
		t.Errorf("Make with a user returned %+v, want user 42", post)
	}
}

type hasOneProfile struct {
	ID     int64
	UserID int64
	Bio    string
}

func (hasOneProfile) TableName() string { return "factorytest_profiles" }

type hasOneUser struct {
	ID      int64
	Name    string
	Profile *hasOneProfile `model:"has_one,foreign_key=user_id"`
}

func (hasOneUser) TableName() string { return "factorytest_has_one_users" }

func TestHasOneAndAttachModels(t *testing.T) {
	each(t, func(t *testing.T, conn *db.DB, fake *factory.Faker) {
		ctx := factory.WithFaker(conn.Context(t.Context()), fake)
		schema := conn.Schema()
		for _, table := range []string{"factorytest_profiles", "factorytest_has_one_users"} {
			if err := schema.DropIfExists(ctx, table); err != nil {
				t.Fatal(err)
			}
		}
		for table, define := range map[string]func(*db.Blueprint){
			"factorytest_has_one_users": func(table *db.Blueprint) { table.ID(); table.String("name") },
			"factorytest_profiles":      func(table *db.Blueprint) { table.ID(); table.ForeignID("user_id"); table.String("bio") },
		} {
			if err := schema.Create(ctx, table, define); err != nil {
				t.Fatal(err)
			}
		}

		profileFactory := factory.New(func(f *factory.Faker) hasOneProfile {
			return hasOneProfile{Bio: "Laravel dev"}
		})
		userFactory := factory.New(func(f *factory.Faker) hasOneUser {
			return hasOneUser{Name: "Taylor"}
		})

		user, err := userFactory.HasOne("profile", profileFactory).Create(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if user.Profile == nil || user.Profile.Bio != "Laravel dev" || user.Profile.UserID != user.ID {
			t.Fatalf("HasOne did not create and load profile: %+v", user.Profile)
		}

		createdTags, err := tags.CreateMany(ctx, 2)
		if err != nil {
			t.Fatal(err)
		}
		post, err := posts.Attach("tags", createdTags...).Create(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if len(post.Tags) != 2 {
			t.Fatalf("Attach(tags...) attached %d tags, want 2", len(post.Tags))
		}
	})
}
