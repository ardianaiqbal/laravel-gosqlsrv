package telemetry

import "testing"

func TestSanitizeSQL(t *testing.T) {
	cases := []struct {
		query        string
		doubleQuoted bool
		want         string
		ok           bool
	}{
		{`select * from "users" where "email" = 'taylor@laravel.com' and id = 42`, false, `select * from "users" where "email" = ? and id = ?`, true},
		{`select * from t1 where a = $1 and b = ? and c = :name and d = @p2`, false, `select * from t1 where a = $1 and b = ? and c = :name and d = @p2`, true},
		{`select 'it''s', 'a\'b', 1.5e-3, .5, 0x1F, 0b101, X'ff', E'\n', N'ü' from dual`, false, `select ?, ?, ?, ?, ?, ?, ?, ?, ? from dual`, true},
		{`select $$secret$$, $body$it's$body$, $1::int`, false, `select ?, ?, $1::int`, true},
		{"select `secret` from `app`.`t` where x = \"secret\"", true, "select `secret` from `app`.`t` where x = ?", true},
		{`select "secret" from t -- don't 'leak'` + "\nwhere x = 'y' /* it's */", false, `select "secret" from t -- don't 'leak'` + "\nwhere x = ? /* it's */", true},
		{`select 'unterminated`, false, "", false},
		{`update posts set votes = votes + 1 where id = 7`, false, `update posts set votes = votes + ? where id = ?`, true},
		{`select [col 1], [a]]b] from [dbo].[orders] where [id] = @p1 and [name] = N'alice'`, false, `select [col 1], [a]]b] from [dbo].[orders] where [id] = @p1 and [name] = ?`, true},
	}
	for _, c := range cases {
		got, ok := SanitizeSQL(c.query, c.doubleQuoted)
		if got != c.want || ok != c.ok {
			t.Errorf("SanitizeSQL(%q) = %q, %v, want %q, %v", c.query, got, ok, c.want, c.ok)
		}
	}
}
