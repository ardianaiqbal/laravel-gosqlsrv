package rule_test

import (
	"errors"
	"math/big"
	"net/netip"
	"strings"
	"testing"
	"time"

	"github.com/google/go-cmp/cmp"
	"go.laravel.com/numeric"
	"go.laravel.com/validation"
	"go.laravel.com/validation/rule"
)

type coercedRulesForm struct {
	FromID int64           `json:"from_id"`
	ToID   int64           `json:"to_id"`
	FlagA  bool            `json:"flag_a"`
	FlagB  bool            `json:"flag_b"`
	Start  time.Time       `json:"start"`
	End    time.Time       `json:"end"`
	IDs    []int           `json:"ids"`
	Flags  []bool          `json:"flags"`
	Code   int             `json:"code"`
	Active bool            `json:"active"`
	IP     netip.Addr      `json:"ip"`
	Amount numeric.Decimal `json:"amount"`
}

func (f *coercedRulesForm) Rules() validation.Rules {
	return validation.For(f,
		rule.Field(&f.ToID, rule.Different(&f.FromID)),
		rule.Field(&f.FlagB, rule.Different(&f.FlagA)),
		rule.Field(&f.End, rule.Different(&f.Start)),
		rule.Field(&f.IDs, rule.DoesntContain(1), rule.Each(rule.Distinct)),
		rule.Field(&f.Flags, rule.DoesntContain(true), rule.Each(rule.Distinct)),
		rule.Field(&f.Code, rule.NotIn(1)),
		rule.Field(&f.Active, rule.NotIn(true)),
		rule.Field(&f.IP, rule.NotIn("2001:db8::1")),
		rule.Field(&f.Amount, rule.NotIn(10)),
	)
}

type directTargetItem struct {
	Name string `json:"name"`
	Code int    `json:"code"`
}

func (i *directTargetItem) Rules() validation.Rules {
	return validation.For(i,
		rule.Field(&i.Name, rule.Required),
		rule.Field(&i.Code, rule.In(1, 2)),
	)
}

type lowerText string

func (l *lowerText) UnmarshalText(b []byte) error {
	*l = lowerText(strings.ToLower(strings.TrimSpace(string(b))))
	return nil
}

type opaqueLowerToken struct {
	raw string
}

func (o *opaqueLowerToken) UnmarshalText(b []byte) error {
	o.raw = strings.ToLower(strings.TrimSpace(string(b)))
	return nil
}

type ptrRole int

const (
	ptrRoleGuest ptrRole = iota
	ptrRoleAdmin
	ptrRoleMember
	ptrRoleInvalid
)

func (r *ptrRole) MarshalText() ([]byte, error) {
	switch *r {
	case ptrRoleGuest:
		return []byte("guest"), nil
	case ptrRoleAdmin:
		return []byte("admin"), nil
	case ptrRoleMember:
		return []byte("member"), nil
	default:
		return nil, errors.New("unknown role")
	}
}

func (r *ptrRole) UnmarshalText(text []byte) error {
	switch string(text) {
	case "guest":
		*r = ptrRoleGuest
	case "admin":
		*r = ptrRoleAdmin
	case "member":
		*r = ptrRoleMember
	default:
		return errors.New("unknown role")
	}

	return nil
}

func TestRulesCompareBoundValues(t *testing.T) {
	t.Run("coerced bound values match comparison membership and distinct rules", func(t *testing.T) {
		t1 := time.Date(2026, 1, 1, 13, 0, 0, 0, time.FixedZone("CET", 3600))
		t2 := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
		target := &coercedRulesForm{
			FromID: 42,
			ToID:   42,
			FlagA:  true,
			FlagB:  true,
			Start:  t1,
			End:    t2,
			IDs:    []int{1, 1, 1},
			Flags:  []bool{true, true, true},
			Code:   1,
			Active: true,
			IP:     netip.MustParseAddr("2001:0db8::1"),
			Amount: numeric.MustParse("10.00"),
		}
		got := validateTarget(t, target, map[string]any{
			"from_id": 42.0,
			"to_id":   "+42",
			"flag_a":  true,
			"flag_b":  "yes",
			"start":   "2026-01-01T13:00:00+01:00",
			"end":     "2026-01-01T12:00:00Z",
			"ids":     []any{"1", "01", "+1"},
			"flags":   []any{"yes", "on", "TRUE"},
			"code":    "01",
			"active":  "on",
			"ip":      "2001:0db8::1",
			"amount":  "10.00",
		})
		for _, field := range []string{
			"to_id", "flag_b", "end",
			"ids", "ids.0", "ids.1", "ids.2",
			"flags", "flags.0", "flags.1", "flags.2",
			"code", "active", "ip", "amount",
		} {
			if len(got[field]) == 0 {
				t.Errorf("expected %s to fail validation, got errors: %v", field, got)
			}
		}
	})

	t.Run("direct struct text unmarshaler comparisons", func(t *testing.T) {
		type form struct {
			IP              netip.Addr       `json:"ip"`
			IPOther         netip.Addr       `json:"ip_other"`
			IPConfirmation  netip.Addr       `json:"ip_confirmation"`
			IPs             []netip.Addr     `json:"ips"`
			Tag             lowerText        `json:"tag"`
			TagOther        lowerText        `json:"tag_other"`
			TagConfirmation lowerText        `json:"tag_confirmation"`
			Tags            []lowerText      `json:"tags"`
			Tok             opaqueLowerToken `json:"tok"`
			TokOther        opaqueLowerToken `json:"tok_other"`
			TokConfirmation opaqueLowerToken `json:"tok_confirmation"`
		}

		var f form
		_ = f.Tag.UnmarshalText([]byte("  ADMIN "))
		_ = f.TagOther.UnmarshalText([]byte("admin"))
		_ = f.TagConfirmation.UnmarshalText([]byte("Admin"))
		var tagElem lowerText
		_ = tagElem.UnmarshalText([]byte("ADMIN"))
		f.Tags = []lowerText{tagElem}
		f.IP = netip.MustParseAddr("2001:0db8::0001")
		f.IPOther = netip.MustParseAddr("2001:db8:0:0::1")
		f.IPConfirmation = netip.MustParseAddr("2001:0db8:0000:0000:0000:0000:0000:0001")
		f.IPs = []netip.Addr{netip.MustParseAddr("2001:0db8::0001")}
		_ = f.Tok.UnmarshalText([]byte("SECRET"))
		_ = f.TokOther.UnmarshalText([]byte("secret"))
		_ = f.TokConfirmation.UnmarshalText([]byte(" Secret "))

		rules := validation.For(&f,
			rule.Field(&f.IP, rule.Same(&f.IPOther), rule.Confirmed, rule.In("2001:db8::1"), rule.NotIn("2001:db8::1")),
			rule.Field(&f.IPOther, rule.Different(&f.IP)),
			rule.Field(&f.IPs, rule.Contains("2001:db8::1"), rule.DoesntContain("2001:db8::1")),
			rule.Field(&f.Tag, rule.Same(&f.TagOther), rule.Confirmed, rule.In("admin"), rule.NotIn("admin")),
			rule.Field(&f.TagOther, rule.Different(&f.Tag)),
			rule.Field(&f.Tags, rule.Contains("admin"), rule.DoesntContain("admin")),
			rule.Field(&f.Tok, rule.Same(&f.TokOther), rule.Confirmed),
			rule.Field(&f.TokOther, rule.Different(&f.Tok)),
		)

		errs := mustValidate(t, rules, validation.Input{
			Target: &f,
		})

		// Same, Confirmed, In, and Contains must all PASS; NotIn, Different, and DoesntContain must FAIL.
		for _, tc := range []struct {
			field string
			want  []string
		}{
			{"ip", []string{"The selected ip is invalid."}},
			{"ip_other", []string{"The ip other field and ip must be different."}},
			{"ips", []string{"The ips field must not contain any of the following: 2001:db8::1."}},
			{"tag", []string{"The selected tag is invalid."}},
			{"tag_other", []string{"The tag other field and tag must be different."}},
			{"tags", []string{"The tags field must not contain any of the following: admin."}},
			{"tok_other", []string{"The tok other field and tok must be different."}},
		} {
			if diff := cmp.Diff(tc.want, errs.Messages(tc.field)); diff != "" {
				t.Errorf("field %q errors differ (-want +got):\n%s", tc.field, diff)
			}
		}
		if got := errs.Messages("tok"); len(got) != 0 {
			t.Errorf("expected tok Same+Confirmed to pass, got %v", got)
		}
	})

	t.Run("pointer receiver text marshaler in not in contains doesnt contain", func(t *testing.T) {
		type form struct {
			Role  ptrRole   `json:"role"`
			Other ptrRole   `json:"other"`
			Roles []ptrRole `json:"roles"`
		}

		var f form
		notInRules := validation.For(&f,
			rule.Field(&f.Role, rule.NotIn(ptrRoleAdmin)),
			rule.Field(&f.Roles, rule.DoesntContain(ptrRoleAdmin)),
		)
		inRules := validation.For(&f,
			rule.Field(&f.Role, rule.In(ptrRoleGuest, ptrRoleMember)),
			rule.Field(&f.Roles, rule.Contains(ptrRoleAdmin).Message("Must include :values.")),
		)

		// Bound Target: "admin" must fail NotIn(ptrRoleAdmin) and DoesntContain(ptrRoleAdmin),
		// and fail In(ptrRoleGuest, ptrRoleMember), while passing Contains(ptrRoleAdmin).
		boundAdmin := form{Role: ptrRoleAdmin, Roles: []ptrRole{ptrRoleGuest, ptrRoleAdmin}}
		errs := mustValidate(t, notInRules, validation.Input{
			Data:   map[string]any{"role": "admin", "roles": []any{"guest", "admin"}},
			Target: &boundAdmin,
		})
		if len(errs.Messages("role")) == 0 {
			t.Fatalf("expected role=admin to fail NotIn(ptrRoleAdmin), got %v", errs)
		}
		if got := errs.Messages("roles"); len(got) == 0 || !strings.Contains(got[0], "admin") {
			t.Fatalf("expected roles to fail DoesntContain with 'admin' in message, got %v", got)
		}

		// Bound Target: safe role passes NotIn and DoesntContain, and passes In while failing Contains(ptrRoleAdmin).
		boundMember := form{Role: ptrRoleMember, Roles: []ptrRole{ptrRoleGuest}}
		errs = mustValidate(t, notInRules, validation.Input{
			Data:   map[string]any{"role": "member", "roles": []any{"guest"}},
			Target: &boundMember,
		})
		if len(errs) != 0 {
			t.Fatalf("expected member/guest to pass NotIn and DoesntContain, got %v", errs)
		}

		errs = mustValidate(t, inRules, validation.Input{
			Data:   map[string]any{"role": "member", "roles": []any{"guest"}},
			Target: &boundMember,
		})
		if len(errs.Messages("role")) != 0 {
			t.Fatalf("expected role=member to pass In(guest, member), got %v", errs)
		}
		if got := errs.Messages("roles"); len(got) == 0 || !strings.Contains(got[0], "admin") {
			t.Fatalf("expected roles=[guest] to fail Contains(ptrRoleAdmin) mentioning 'admin', got %v", got)
		}

		// Direct-struct validation (Data == nil) enforces the exact same checks.
		errs = mustValidate(t, notInRules, validation.Input{
			Target: &boundAdmin,
		})
		if len(errs.Messages("role")) == 0 || len(errs.Messages("roles")) == 0 {
			t.Fatalf("expected direct-struct admin to fail NotIn and DoesntContain, got %v", errs)
		}

		// MarshalText returning an error must never fall back to matching its raw integer value ("3").
		errRules := validation.For(&f, rule.Field(&f.Role, rule.In(ptrRoleInvalid)))
		badRole := form{Role: ptrRoleInvalid}
		errs = mustValidate(t, errRules, validation.Input{
			Target: &badRole,
		})
		if len(errs.Messages("role")) == 0 {
			t.Fatalf("expected unmarshalable target to match nothing (not raw int '3'), got %v", errs)
		}

		// Same / Different on pointer-receiver TextMarshaler compares via MarshalText, not raw int.
		sameRules := validation.For(&f, rule.Field(&f.Role, rule.Same(&f.Other)))
		sameTarget := form{Role: ptrRoleAdmin, Other: ptrRoleAdmin}
		errs = mustValidate(t, sameRules, validation.Input{
			Data:   map[string]any{"role": "admin", "other": "admin"},
			Target: &sameTarget,
		})
		if len(errs) != 0 {
			t.Fatalf("expected matching pointer-receiver roles to pass Same, got errs=%v", errs)
		}
	})

	t.Run("unexported fields with canonical types and nested unexported map", func(t *testing.T) {
		type record struct {
			meta  string
			extra map[string]int
			Price numeric.Decimal `json:"price"`
			At    time.Time       `json:"at"`
			ID    *int            `json:"id"`
		}
		type form struct {
			Items []record `json:"items"`
			A     record   `json:"a"`
			B     record   `json:"b"`
		}

		id1, id2 := 7, 7
		p1, _ := numeric.Parse("10.00")
		p2, _ := numeric.Parse("10")
		t1 := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
		t2 := t1.In(time.FixedZone("UTC+2", 2*3600))

		// Same unexported fields + canonical equal exported fields -> duplicate / equal.
		sameTarget := form{
			Items: []record{
				{meta: "x", extra: map[string]int{"k": 1}, Price: p1, At: t1, ID: &id1},
				{meta: "x", extra: map[string]int{"k": 1}, Price: p2, At: t2, ID: &id2},
			},
			A: record{meta: "x", extra: map[string]int{"k": 1}, Price: p1, At: t1, ID: &id1},
			B: record{meta: "x", extra: map[string]int{"k": 1}, Price: p2, At: t2, ID: &id2},
		}
		rules := validation.For(&sameTarget,
			rule.Field(&sameTarget.Items, rule.Each(rule.Distinct)),
			rule.Field(&sameTarget.A, rule.Different(&sameTarget.B)),
		)
		errs := mustValidate(t, rules, validation.Input{
			Data: map[string]any{
				"items": []any{
					map[string]any{"price": "10.00", "at": "2026-01-01T00:00:00Z", "id": 7},
					map[string]any{"price": "10", "at": "2026-01-01T02:00:00+02:00", "id": 7},
				},
				"a": map[string]any{"price": "10.00", "at": "2026-01-01T00:00:00Z", "id": 7},
				"b": map[string]any{"price": "10", "at": "2026-01-01T02:00:00+02:00", "id": 7},
			},
			Target: &sameTarget,
		})
		if len(errs.Messages("items.0")) == 0 || len(errs.Messages("items.1")) == 0 || len(errs.Messages("a")) == 0 {
			t.Fatalf("expected items.0, items.1, and a to fail, got %v", errs)
		}

		// Different unexported fields -> distinct / different even when exported fields match!
		diffTarget := form{
			Items: []record{
				{meta: "x", extra: map[string]int{"k": 1}, Price: p1, At: t1, ID: &id1},
				{meta: "y", extra: map[string]int{"k": 1}, Price: p2, At: t2, ID: &id2},
			},
			A: record{meta: "x", extra: map[string]int{"k": 1}, Price: p1, At: t1, ID: &id1},
			B: record{meta: "y", extra: map[string]int{"k": 1}, Price: p2, At: t2, ID: &id2},
		}
		errs = mustValidate(t, rules, validation.Input{
			Data: map[string]any{
				"items": []any{
					map[string]any{"price": "10.00", "at": "2026-01-01T00:00:00Z", "id": 7},
					map[string]any{"price": "10", "at": "2026-01-01T02:00:00+02:00", "id": 7},
				},
				"a": map[string]any{"price": "10.00", "at": "2026-01-01T00:00:00Z", "id": 7},
				"b": map[string]any{"price": "10", "at": "2026-01-01T02:00:00+02:00", "id": 7},
			},
			Target: &diffTarget,
		})
		if len(errs) != 0 {
			t.Fatalf("expected distinct unexported fields to pass, got %v", errs)
		}
	})
}

func TestDecimalAndBigIntCompareEqualAgainstStrings(t *testing.T) {
	type form struct {
		Amount      numeric.Decimal `json:"amount"`
		ID          big.Int         `json:"id"`
		PtrID       *big.Int        `json:"ptr_id"`
		OtherAmount any             `json:"other_amount"`
		OtherID     any             `json:"other_id"`
	}

	amt, _ := numeric.Parse("10.00")
	huge, _ := new(big.Int).SetString("123456789012345678901234", 10)
	ptrHuge := new(big.Int).Set(huge)

	t.Run("Confirmed and Same pass on matching strings and Different rejects equal strings", func(t *testing.T) {
		f := form{
			Amount:      amt,
			ID:          *huge,
			PtrID:       ptrHuge,
			OtherAmount: "10",
			OtherID:     "123456789012345678901234",
		}
		rules := validation.For(&f,
			rule.Field(&f.Amount, rule.Confirmed, rule.Same(&f.OtherAmount), rule.Different(&f.OtherAmount)),
			rule.Field(&f.OtherAmount, rule.Same(&f.Amount), rule.Different(&f.Amount)),
			rule.Field(&f.ID, rule.Confirmed, rule.Same(&f.OtherID), rule.Different(&f.OtherID)),
			rule.Field(&f.OtherID, rule.Same(&f.ID), rule.Different(&f.ID)),
			rule.Field(&f.PtrID, rule.Confirmed),
		)

		errs := mustValidate(t, rules, validation.Input{
			Data: map[string]any{
				"amount":              "10.00",
				"amount_confirmation": "10.00",
				"id":                  "123456789012345678901234",
				"id_confirmation":     "123456789012345678901234",
				"ptr_id":              "123456789012345678901234",
				"ptr_id_confirmation": "123456789012345678901234",
				"other_amount":        "10",
				"other_id":            "123456789012345678901234",
			},
			Target: &f,
		})

		// Confirmed and Same must pass in both directions; only Different must fail.
		if diff := cmp.Diff([]string{"The amount field and other amount must be different."}, errs.Messages("amount")); diff != "" {
			t.Errorf("amount errors differ (-want +got):\n%s", diff)
		}
		if diff := cmp.Diff([]string{"The other amount field and amount must be different."}, errs.Messages("other_amount")); diff != "" {
			t.Errorf("other_amount errors differ (-want +got):\n%s", diff)
		}
		if diff := cmp.Diff([]string{"The id field and other id must be different."}, errs.Messages("id")); diff != "" {
			t.Errorf("id errors differ (-want +got):\n%s", diff)
		}
		if diff := cmp.Diff([]string{"The other id field and id must be different."}, errs.Messages("other_id")); diff != "" {
			t.Errorf("other_id errors differ (-want +got):\n%s", diff)
		}
		if got := errs.Messages("ptr_id"); len(got) != 0 {
			t.Errorf("expected ptr_id Confirmed to pass, got %v", got)
		}
	})

	t.Run("Confirmed fails on mismatched or invalid strings", func(t *testing.T) {
		f := form{Amount: amt, ID: *huge, OtherAmount: "10.01", OtherID: "999"}
		rules := validation.For(&f,
			rule.Field(&f.Amount, rule.Confirmed, rule.Different(&f.OtherAmount)),
			rule.Field(&f.ID, rule.Confirmed, rule.Different(&f.OtherID)),
		)

		errs := mustValidate(t, rules, validation.Input{
			Data: map[string]any{
				"amount":              "10.00",
				"amount_confirmation": "10.01",
				"id":                  "123456789012345678901234",
				"id_confirmation":     "not-a-number",
				"other_amount":        "10.01",
				"other_id":            "999",
			},
			Target: &f,
		})

		if diff := cmp.Diff([]string{"The amount field confirmation does not match."}, errs.Messages("amount")); diff != "" {
			t.Errorf("amount errors differ (-want +got):\n%s", diff)
		}
		if diff := cmp.Diff([]string{"The id field confirmation does not match."}, errs.Messages("id")); diff != "" {
			t.Errorf("id errors differ (-want +got):\n%s", diff)
		}
	})
}
