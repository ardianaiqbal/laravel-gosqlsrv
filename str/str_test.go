package str_test

import (
	"slices"
	"testing"

	"go.laravel.com/str"
)

func TestStrings(t *testing.T) {
	tests := []struct {
		name string
		got  string
		want string
	}{
		{"Title", str.Title("a nice title"), "A Nice Title"},
		{"Title keeps apostrophes inside words", str.Title("don't stop me now"), "Don't Stop Me Now"},
		{"UpperFirst", str.UpperFirst("élan vital"), "Élan vital"},
		{"Headline from studly case", str.Headline("EmailNotificationSent"), "Email Notification Sent"},
		{"Headline from snake case", str.Headline("first_name"), "First Name"},
		{"Snake keeps capitals in a row together", str.Snake("UserID"), "user_id"},
		{"Snake splits an acronym from the next word", str.Snake("HTTPServer"), "http_server"},
		{"Snake keeps a plural acronym together", str.Snake("UserIDs"), "user_ids"},
		{"Snake keeps a plural acronym before the next word", str.Snake("APIsEnabled"), "apis_enabled"},
		{"Snake still splits an acronym from a word starting with s", str.Snake("URLSafe"), "url_safe"},
		{"Kebab keeps a plural acronym together", str.Kebab("PhotoURLs"), "photo-urls"},
		{"Headline keeps a plural acronym together", str.Headline("UserIDs"), "User Ids"},
		{"Snake from words", str.Snake("create posts-table"), "create_posts_table"},
		{"Kebab", str.Kebab("BlogPost"), "blog-post"},
		{"Studly", str.Studly("blog_post"), "BlogPost"},
		{"Camel", str.Camel("create_posts_table"), "createPostsTable"},
		{"Slug", str.Slug("  Hello   World!  "), "hello-world"},
		{"Slug keeps accents", str.Slug("Café au lait"), "café-au-lait"},
		{"Limit cuts at characters", str.Limit("The quick brown fox", 9), "The quick..."},
		{"Limit counts characters, not bytes", str.Limit("这是一段中文", 2), "这是..."},
		{"Limit leaves short text", str.Limit("Short.", 9), "Short."},
		{"Words", str.Words("Perfectly balanced, as all things should be.", 3), "Perfectly balanced, as..."},
		{"Squish", str.Squish("  laravel    framework  "), "laravel framework"},
		{"Words keeps white space between kept words", str.Words("  Taylor   Otwell  Laravel", 2), "  Taylor   Otwell..."},
		{"Words of none", str.Words("Taylor", 0), "..."},
		{"LowerFirst", str.LowerFirst("Élan"), "élan"},
		{"SlugWith", str.SlugWith("Hello World!", "_"), "hello_world"},
		{"ASCII", str.ASCII("Ünïcödé Straße"), "Unicode Strasse"},
		{"ASCII transliterates Cyrillic", str.ASCII("Привет, мир"), "Privet, mir"},
		{"ASCII drops what it doesn't know", str.ASCII("日本 café"), " cafe"},

		{"After", str.After("app/Http/Kernel", "/"), "Http/Kernel"},
		{"After without a match", str.After("hannah", "xxxx"), "hannah"},
		{"After an empty search", str.After("hannah", ""), "hannah"},
		{"AfterLast", str.AfterLast("app/Http/Kernel", "/"), "Kernel"},
		{"Before", str.Before("ééé hannah", "n"), "ééé ha"},
		{"Before without a match", str.Before("hannah", "xxxx"), "hannah"},
		{"BeforeLast", str.BeforeLast("ééé hannah", "n"), "ééé han"},
		{"Between", str.Between("[a] and [b]", "[", "]"), "a] and [b"},
		{"Between without a start", str.Between("abc", "x", "c"), "ab"},
		{"Between with an empty end", str.Between("abc", "a", ""), "abc"},
		{"BetweenFirst", str.BetweenFirst("[a] and [b]", "[", "]"), "a"},
		{"Take counts characters", str.Take("这是一段中文", 2), "这是"},
		{"Take more than there is", str.Take("abc", 10), "abc"},

		{"Start adds a prefix", str.Start("this/string", "/"), "/this/string"},
		{"Start keeps one prefix", str.Start("//this/string", "/"), "/this/string"},
		{"Finish keeps one cap", str.Finish("this/string//", "/"), "this/string/"},
		{"ReplaceLast", str.ReplaceLast("the fox the dog", "the", "a"), "the fox a dog"},
		{"ReplaceLast of nothing", str.ReplaceLast("abc", "", "x"), "abc"},
		{"ReplaceStart", str.ReplaceStart("Hello World Hello", "Hello", "Hi"), "Hi World Hello"},
		{"ReplaceStart elsewhere", str.ReplaceStart("World Hello", "Hello", "Hi"), "World Hello"},
		{"ReplaceEnd", str.ReplaceEnd("Hello World World", "World", "Laravel"), "Hello World Laravel"},
		{"Swap", str.Swap("Tacos are great!", map[string]string{"Tacos": "Burritos", "great": "fantastic"}), "Burritos are fantastic!"},
		{"Swap never replaces a replacement", str.Swap("ab", map[string]string{"a": "b", "b": "a"}), "ba"},
		{"Swap tries longer keys first", str.Swap("abc", map[string]string{"a": "x", "ab": "y"}), "yc"},
		{"Swap skips an empty key", str.Swap("abc", map[string]string{"": "x"}), "abc"},

		{"LimitWith", str.LimitWith("The quick brown fox", 9, " →"), "The quick →"},
		{"WordsWith", str.WordsWith("Taylor\nOtwell", 1, " (more)"), "Taylor (more)"},
		{"WordWrap", str.WordWrap("The quick brown fox", 10), "The quick\nbrown fox"},
		{"WordWrap keeps a long word whole", str.WordWrap("A very long woooooooooooord.", 8), "A very\nlong\nwoooooooooooord."},
		{"WordWrap keeps line breaks", str.WordWrap("Hello\nthe world", 5), "Hello\nthe\nworld"},
		{"WordWrap keeps a leading space", str.WordWrap(" indented line", 8), " indented\nline"},
		{"WordWrap breaks a repeated space once", str.WordWrap("two  spaces", 3), "two\n spaces"},

		{"PadStart", str.PadStart("42", 5, '0'), "00042"},
		{"PadEnd", str.PadEnd("Alien", 10, '-'), "Alien-----"},
		{"PadBoth puts the extra one at the end", str.PadBoth("Alien", 10, '_'), "__Alien___"},
		{"PadBoth counts characters", str.PadBoth("❤MultiByte☆", 13, '❤'), "❤❤MultiByte☆❤"},
		{"PadStart leaves long text", str.PadStart("Alien", 3, '-'), "Alien"},
		{"Mask to the end", str.Mask("taylor@email.com", '*', 3), "tay*************"},
		{"Mask a length", str.Mask("taylor@email.com", '*', 2, 3), "ta***r@email.com"},
		{"Mask from the end", str.Mask("taylor@example.com", '*', -11, 3), "taylor@***mple.com"},
		{"Mask all but the end", str.Mask("4242424242424242", '*', 0, -4), "************4242"},
		{"Mask counts characters", str.Mask("这是一段中文", '*', 1, 2), "这**段中文"},
		{"Mask past the end", str.Mask("short", '*', 10), "short"},
		{"Deduplicate", str.Deduplicate(" laravel   php  framework ", ' '), " laravel php framework "},
		{"Deduplicate a letter", str.Deduplicate("whaaat", 'a'), "what"},
		{"Deduplicate wide characters", str.Deduplicate("ムだだム", 'だ'), "ムだム"},
		{"Digits", str.Digits("(555) 123-4567"), "5551234567"},
	}
	for _, test := range tests {
		if test.got != test.want {
			t.Errorf("%s: got %q, want %q", test.name, test.got, test.want)
		}
	}
}

func TestPlurals(t *testing.T) {
	plurals := map[string]string{
		"post":        "posts",
		"category":    "categories",
		"movie":       "movies",
		"cookie":      "cookies",
		"zombie":      "zombies",
		"day":         "days",
		"box":         "boxes",
		"status":      "statuses",
		"campus":      "campuses",
		"gas":         "gases",
		"canvas":      "canvases",
		"abuse":       "abuses",
		"hero":        "heroes",
		"photo":       "photos",
		"quiz":        "quizzes",
		"wolf":        "wolves",
		"knife":       "knives",
		"menu":        "menus",
		"criterion":   "criteria",
		"phenomenon":  "phenomena",
		"crisis":      "crises",
		"analysis":    "analyses",
		"matrix":      "matrices",
		"child":       "children",
		"Person":      "People",
		"salesperson": "salespeople",
		"policeman":   "policemen",
		"human":       "humans",
		"news":        "news",
		"software":    "software",
		"wildlife":    "wildlife",
		"café":        "café",
		"Élan":        "Élans",
		"BlogPost":    "BlogPosts",
		"blog_post":   "blog_posts",
		"user_quiz":   "user_quizzes",
		"UserQuiz":    "UserQuizzes",
		"BlogFoot":    "BlogFeet",
		"user_canvas": "user_canvases",
		"iPhone":      "iPhones",
		"CHILD":       "CHILDREN",
	}
	for word, plural := range plurals {
		if got := str.Plural(word); got != plural {
			t.Errorf("Plural(%q) = %q, want %q", word, got, plural)
		}
		if got := str.Plural(plural); got != plural {
			t.Errorf("Plural(%q) = %q, want it unchanged", plural, got)
		}
		if got := str.Singular(plural); got != word {
			t.Errorf("Singular(%q) = %q, want %q", plural, got, word)
		}
		if got := str.Singular(word); got != word {
			t.Errorf("Singular(%q) = %q, want it unchanged", word, got)
		}
	}

	acronyms := map[string]string{
		"APIs":    "API",
		"CPUs":    "CPU",
		"SKUs":    "SKU",
		"IDs":     "ID",
		"URLs":    "URL",
		"UserIDs": "UserID",
		"APIs!":   "API!",
	}
	for plural, singular := range acronyms {
		if got := str.Plural(plural); got != plural {
			t.Errorf("Plural(%q) = %q, want it unchanged", plural, got)
		}
		if got := str.Singular(plural); got != singular {
			t.Errorf("Singular(%q) = %q, want %q", plural, got, singular)
		}
	}

	for singular, plural := range map[string]string{
		"UserID":     "UserIDs",
		"PhotoURL":   "PhotoURLs",
		"user_ID":    "user_IDs",
		"UserAPI":    "UserAPIs",
		"UserCPU":    "UserCPUs",
		"UserBUS":    "UserBUSES",
		"user_CHILD": "user_CHILDREN",
	} {
		if got := str.Plural(singular); got != plural {
			t.Errorf("Plural(%q) = %q, want %q", singular, got, plural)
		}
		if got := str.Singular(plural); got != singular {
			t.Errorf("Singular(%q) = %q, want %q", plural, got, singular)
		}
	}

	for _, word := range []string{"UserIDS", "UserSMS", "UserNEWS"} {
		if got := str.Plural(word); got != word {
			t.Errorf("Plural(%q) = %q, want it unchanged", word, got)
		}
	}

	// Non-acronyms ending in "Is" keep normal word inflection.
	if got := str.Plural("Is"); got != "Are" {
		t.Errorf("Plural(%q) = %q, want %q", "Is", got, "Are")
	}
	if got := str.Plural("UserIs"); got != "UserAre" {
		t.Errorf("Plural(%q) = %q, want %q", "UserIs", got, "UserAre")
	}
	if got := str.Plural("AP Is"); got != "AP Are" {
		t.Errorf("Plural(%q) = %q, want %q", "AP Is", got, "AP Are")
	}

	for _, singular := range []string{"house", "bus", "mouse", "series", "address"} {
		if got := str.Singular(str.Plural(singular)); got != singular {
			t.Errorf("Singular(Plural(%q)) = %q", singular, got)
		}
	}
}

func TestPluralWithACount(t *testing.T) {
	for count, want := range map[int]string{0: "comments", 1: "comment", 2: "comments", -1: "comment"} {
		if got := str.Plural("comment", count); got != want {
			t.Errorf("Plural(comment, %d) = %q, want %q", count, got, want)
		}
	}
}

func TestSplitUpper(t *testing.T) {
	tests := map[string][]string{
		"laravelFramework":          {"laravel", "Framework"},
		"LaravelPHPFramework":       {"Laravel", "P", "H", "P", "Framework"},
		"ÖffentlicheÜberraschungen": {"Öffentliche", "Überraschungen"},
		"Laravel_p_h_p_framework":   {"Laravel_p_h_p_framework"},
		"":                          nil,
	}
	for s, want := range tests {
		if got := str.SplitUpper(s); !slices.Equal(got, want) {
			t.Errorf("SplitUpper(%q) = %q, want %q", s, got, want)
		}
	}
}

func TestWordCount(t *testing.T) {
	if got := str.WordCount(" Hello   world \n"); got != 2 {
		t.Errorf("WordCount = %d, want 2", got)
	}
}

func TestExcerpt(t *testing.T) {
	tests := []struct {
		s, phrase string
		radius    int
		want      string
	}{
		{"This is my name", "my", 3, "...is my na..."},
		{"This is my name", "name", 3, "...my name"},
		{"This is my name", "This", 3, "This is..."},
		{"This is my name", "MY", 3, "...is my na..."},
		{"This is my name", "my", 100, "This is my name"},
		{"This is my name", "", 4, "This..."},
		{"This is my name", "my", 0, "...my..."},
		{"This is my name", "my", -3, "...my..."},
		{"Ölçü birimi", "birimi", 2, "...ü birimi"},
	}
	for _, test := range tests {
		got, ok := str.Excerpt(test.s, test.phrase, test.radius)
		if !ok || got != test.want {
			t.Errorf("Excerpt(%q, %q, %d) = %q, %v, want %q", test.s, test.phrase, test.radius, got, ok, test.want)
		}
	}
	if got, ok := str.Excerpt("This is my name", "nothing", 3); ok {
		t.Errorf("Excerpt found %q in text without the phrase", got)
	}
}

func TestResembles(t *testing.T) {
	tests := []struct {
		pattern, s string
		want       bool
	}{
		{"/", "/", true},
		{"/", " /", false},
		{"*/", "/a/", true},
		{"/*", "/", true},
		{"*", "", true},
		{"git *", "git log\nmain", true},
		{"foo/*/baz", "foo/bar/baz", true},
		{"foo/*/baz", "foo/bar/qux", false},
		{"*.dev", "app.test.dev", true},
		{"a*b*c", "aXbYc", true},
		{"a*b*c", "aXbY", false},
		{"Foo", "foo", false},
		{"blah/baz", "blah/baz/foo", false},
		{"ä*", "ä/", true},
	}
	for _, test := range tests {
		if got := str.Resembles(test.s, test.pattern); got != test.want {
			t.Errorf("Resembles(%q, %q) = %v, want %v", test.s, test.pattern, got, test.want)
		}
	}
}
