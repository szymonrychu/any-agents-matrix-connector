package policy_test

import (
	"regexp"
	"strings"
	"testing"

	"github.com/szymonrychu/any-agents-matrix-connector/internal/config"
	. "github.com/szymonrychu/any-agents-matrix-connector/internal/policy"
)

const (
	room   = "!a:example.com"
	alias  = "#chat:example.com"
	sender = "@facebook_1:example.com"
	fb     = "1"
	name   = "Alice Smith"
)

func subj(mod ...func(*Subject)) Subject {
	s := Subject{RoomID: room, RoomAlias: alias, RoomKind: "dm", SenderID: sender, SenderFacebookID: fb, SenderName: name}
	for _, f := range mod {
		f(&s)
	}
	return s
}

func roomOnly(mod ...func(*Subject)) Subject {
	return subj(append([]func(*Subject){func(s *Subject) { s.SenderID, s.SenderFacebookID, s.SenderName = "", "", "" }}, mod...)...)
}

func member(id, facebook, who string) Subject {
	return subj(func(s *Subject) { s.SenderID, s.SenderFacebookID, s.SenderName = id, facebook, who })
}

func rule(id int64, list, kind, value string) Rule {
	return Rule{ID: id, List: list, Kind: kind, Value: value}
}

func rl(id int64) Decision { return Decision{Allowed: true, RuleID: id, Source: SourceRule} }
func dflt() Decision       { return Decision{Allowed: false, Reason: NotAllowed, Source: SourceDefault} }
func ruleDeny(kind string, id int64) Decision {
	return Decision{Reason: Denied(kind), RuleID: id, Source: SourceRule}
}

func check(t *testing.T, label string, got, want Decision) {
	t.Helper()
	if got != want {
		t.Errorf("%s: got %+v, want %+v", label, got, want)
	}
}

func TestEvaluate_ExpectedOutcome(t *testing.T) {
	rules := []Rule{}
	check(t, "no rules", Evaluate(subj(), rules, "deny"), dflt())
	rules = append(rules, rule(1, "allow", "room", room))
	check(t, "allow room", Evaluate(subj(), rules, "deny"), rl(1))
	rules = append(rules, rule(2, "deny", "facebook", fb))
	check(t, "deny facebook", Evaluate(subj(), rules, "deny"), ruleDeny("facebook", 2))
}

func TestEvaluate_DefaultDenyWithNoRules(t *testing.T) {
	for n, s := range []Subject{
		subj(),
		subj(func(s *Subject) { s.RoomAlias, s.RoomKind, s.SenderFacebookID, s.SenderName = "", "", "", "" }),
		subj(func(s *Subject) { s.RoomKind = "group" }),
		subj(func(s *Subject) { s.RoomKind, s.SenderID, s.SenderFacebookID = "matrix", "@someone:other", "" }),
	} {
		check(t, "subject "+string(rune('0'+n)), Evaluate(s, nil, "deny"), dflt())
	}
}

func TestEvaluate_DefaultAllow(t *testing.T) {
	want := Decision{Allowed: true, Source: SourceDefault}
	check(t, "sender", Evaluate(subj(), nil, "allow"), want)
	check(t, "room only", Evaluate(roomOnly(), nil, "allow"), want)
}

func TestEvaluate_UnknownDefaultPolicyDenies(t *testing.T) {
	for _, def := range []string{"maybe", "", "ALLOW", " allow"} {
		check(t, "default "+def, Evaluate(subj(), nil, def), dflt())
	}
}

func TestEvaluate_UnknownListOrKindNeverMatches(t *testing.T) {
	rules := []Rule{
		rule(1, "permit", "room", room),
		rule(2, "allow", "regex", ".*"),
		rule(3, "allow", "room", ""),
		rule(4, "allow", "alias", ""),
		rule(5, "allow", "facebook", ""),
		rule(6, "allow", "user", ""),
	}
	check(t, "unknown", Evaluate(subj(), rules, "deny"), dflt())
	s := subj(func(s *Subject) { s.RoomAlias, s.SenderFacebookID = "", "" })
	check(t, "empty values", Evaluate(s, rules, "deny"), dflt())
	// A deny of an unknown kind does not deny, a deny of an unknown list neither.
	check(t, "unknown deny", Evaluate(subj(), []Rule{rule(1, "block", "room", room), rule(2, "deny", "regex", "x")}, "allow"),
		Decision{Allowed: true, Source: SourceDefault})
}

func TestEvaluate_DenyWinsOnEveryKey(t *testing.T) {
	allows := []Rule{
		rule(1, "allow", "room", room), rule(2, "allow", "alias", alias),
		rule(3, "allow", "user", sender), rule(4, "allow", "facebook", fb),
	}
	denies := map[string]Rule{
		"room": rule(10, "deny", "room", room), "alias": rule(11, "deny", "alias", alias),
		"user": rule(12, "deny", "user", sender), "facebook": rule(13, "deny", "facebook", fb),
		"display_name": rule(14, "deny", "display_name", name),
	}
	for kind, r := range denies {
		for _, def := range []string{"deny", "allow"} {
			check(t, kind+"/"+def, Evaluate(subj(), append(append([]Rule{}, allows...), r), def), ruleDeny(kind, r.ID))
		}
	}
	// Every deny matches: the lowest id is reported, whatever the input order.
	every := []Rule{denies["display_name"], denies["alias"], allows[0], allows[1], allows[2], allows[3], denies["user"], denies["room"], rule(9, "deny", "facebook", fb)}
	check(t, "lowest", Evaluate(subj(), every, "allow"), ruleDeny("facebook", 9))
	// A deny on an unrelated value does not refuse.
	others := []Rule{
		rule(20, "deny", "room", "!b:example.com"), rule(21, "deny", "alias", "#other:example.com"),
		rule(22, "deny", "user", "@facebook_2:example.com"), rule(23, "deny", "facebook", "2"),
		rule(24, "deny", "display_name", "Bob"), allows[0],
	}
	check(t, "unrelated", Evaluate(subj(), others, "deny"), rl(1))
}

func TestEvaluate_DisplayNameDeniesButNeverAllows(t *testing.T) {
	r := rule(5, "deny", "display_name", "alice SMITH")
	for _, who := range []string{"Alice Smith", "ALICE SMITH", "alice smith"} {
		got := Evaluate(subj(func(s *Subject) { s.SenderName = who }), []Rule{rule(1, "allow", "room", room), r}, "deny")
		check(t, who, got, ruleDeny("display_name", 5))
	}
	// Case folding, not just lower casing.
	got := Evaluate(subj(func(s *Subject) { s.SenderName = "STRASSE" }), []Rule{rule(6, "deny", "display_name", "stra\u00dfe")}, "allow")
	check(t, "strasse", got, ruleDeny("display_name", 6))
	dfltAllow := Decision{Allowed: true, Source: SourceDefault}
	check(t, "other name", Evaluate(subj(func(s *Subject) { s.SenderName = "Alice" }), []Rule{r}, "allow"), dfltAllow)
	check(t, "no name", Evaluate(subj(func(s *Subject) { s.SenderName = "" }), []Rule{r}, "allow"), dfltAllow)
	// An allow display_name rule that bypassed validation never grants access.
	check(t, "smuggled", Evaluate(subj(), []Rule{rule(1, "allow", "display_name", name)}, "deny"), dflt())
	if _, err := ValidateRule("allow", "display_name", name); err == nil ||
		!strings.HasPrefix(err.Error(), "kind:") || !strings.Contains(err.Error(), "chosen by the sender") ||
		!strings.Contains(err.Error(), "cannot grant access") {
		t.Errorf("allow display_name: %v", err)
	}
}

func TestEvaluate_AllowRoomAndAllowUser(t *testing.T) {
	roomRule := rule(3, "allow", "room", room)
	for _, who := range [][3]string{{sender, fb, name}, {"@facebook_77:example.com", "77", "Bob"}, {"@matrixuser:other", "", ""}} {
		s := subj(func(s *Subject) { s.SenderID, s.SenderFacebookID, s.SenderName = who[0], who[1], who[2] })
		check(t, who[0], Evaluate(s, []Rule{roomRule}, "deny"), rl(3))
	}
	aliasRule := rule(4, "allow", "alias", alias)
	check(t, "alias", Evaluate(subj(), []Rule{aliasRule}, "deny"), rl(4))
	check(t, "lowest room-side", Evaluate(subj(), []Rule{aliasRule, roomRule}, "deny"), rl(3))
	userRule := rule(1, "allow", "user", sender)
	check(t, "room side first", Evaluate(subj(), []Rule{userRule, aliasRule}, "deny"), rl(4))
	check(t, "other room", Evaluate(subj(), []Rule{rule(5, "allow", "room", "!b:example.com")}, "deny"), dflt())
	check(t, "no alias", Evaluate(subj(func(s *Subject) { s.RoomAlias = "" }), []Rule{aliasRule}, "deny"), dflt())
	for _, id := range []string{room, "!b:example.com", "!c:other"} {
		s := subj(func(s *Subject) { s.RoomID, s.RoomAlias = id, "" })
		check(t, "user rule in "+id, Evaluate(s, []Rule{userRule}, "deny"), rl(1))
	}
	fbRule := rule(2, "allow", "facebook", fb)
	check(t, "facebook", Evaluate(subj(func(s *Subject) { s.RoomID = "!b:example.com" }), []Rule{fbRule}, "deny"), rl(2))
	check(t, "lowest sender-side", Evaluate(subj(), []Rule{fbRule, userRule}, "deny"), rl(1))
	check(t, "no facebook id", Evaluate(subj(func(s *Subject) { s.SenderFacebookID = "" }), []Rule{fbRule}, "deny"), dflt())
	other := subj(func(s *Subject) { s.SenderID, s.SenderFacebookID = "@facebook_2:example.com", "2" })
	check(t, "other sender", Evaluate(other, []Rule{userRule, fbRule}, "deny"), dflt())
	denyRoom := rule(9, "deny", "room", "!b:example.com")
	check(t, "denied room", Evaluate(subj(func(s *Subject) { s.RoomID = "!b:example.com" }), []Rule{userRule, denyRoom}, "deny"), ruleDeny("room", 9))
}

func TestEvaluate_InfrastructureAndEncryptedRefused(t *testing.T) {
	rules := []Rule{rule(1, "allow", "room", room), rule(2, "allow", "alias", alias), rule(3, "allow", "user", sender), rule(4, "allow", "facebook", fb)}
	infra := Decision{Reason: RoomInfrastructure, Source: SourceRoom}
	enc := Decision{Reason: RoomEncrypted, Source: SourceRoom}
	for _, def := range []string{"deny", "allow"} {
		check(t, "infra", Evaluate(subj(func(s *Subject) { s.RoomKind = "infrastructure" }), rules, def), infra)
		check(t, "encrypted", Evaluate(subj(func(s *Subject) { s.Encrypted = true }), rules, def), enc)
		both := subj(func(s *Subject) { s.RoomKind, s.Encrypted = "infrastructure", true })
		check(t, "infra before encryption and deny rules", Evaluate(both, []Rule{rule(0, "deny", "room", room)}, def), infra)
		check(t, "encrypted before deny rules", Evaluate(subj(func(s *Subject) { s.Encrypted = true }), []Rule{rule(0, "deny", "room", room)}, def), enc)
		check(t, "infra room only", Evaluate(roomOnly(func(s *Subject) { s.RoomKind = "infrastructure" }), rules, def), infra)
	}
}

func TestEvaluate_FacebookAllowDoesNotMatchOtherServer(t *testing.T) {
	id := config.Identity{UserID: "@bot:example.com", PuppetPattern: regexp.MustCompile("^@facebook_(?P<id>[0-9]+):")}
	rules := []Rule{rule(1, "allow", "facebook", "100000000000001")}
	decide := func(who string) Decision {
		s := Subject{RoomID: "!r:example.com", RoomKind: "dm", SenderID: who, SenderFacebookID: id.FacebookID(who), SenderName: "Alice"}
		return Evaluate(s, rules, "deny")
	}
	check(t, "own server", decide("@facebook_100000000000001:example.com"), rl(1))
	check(t, "other server", decide("@facebook_100000000000001:evil.example"), dflt())
	check(t, "server that starts like ours", decide("@facebook_100000000000001:example.com.evil.example"), dflt())
}

const v12Room = "!OBcFGV30jyOrJmTuKqlh-rHGj8vXBVczfgjZQWif_Mw"

func TestValidateRule_Formats(t *testing.T) {
	accepted := []struct {
		in   [3]string
		want [3]string
	}{
		{[3]string{"allow", "user", "  @alice:hs.example "}, [3]string{"allow", "user", "@alice:hs.example"}},
		{[3]string{"deny", "user", "@facebook_1:hs:8448"}, [3]string{"deny", "user", "@facebook_1:hs:8448"}},
		{[3]string{"allow", "facebook", "\t1234567890\n"}, [3]string{"allow", "facebook", "1234567890"}},
		{[3]string{"deny", "facebook", strings.Repeat("9", 32)}, [3]string{"deny", "facebook", strings.Repeat("9", 32)}},
		{[3]string{"allow", "room", " !abc:hs "}, [3]string{"allow", "room", "!abc:hs"}},
		{[3]string{"deny", "room", "!abc:hs"}, [3]string{"deny", "room", "!abc:hs"}},
		{[3]string{"allow", "room", v12Room}, [3]string{"allow", "room", v12Room}},
		{[3]string{"deny", "room", " " + v12Room}, [3]string{"deny", "room", v12Room}},
		{[3]string{"allow", "alias", "#chat:hs"}, [3]string{"allow", "alias", "#chat:hs"}},
		{[3]string{"deny", "alias", " #chat:hs"}, [3]string{"deny", "alias", "#chat:hs"}},
		{[3]string{"deny", "display_name", "  Alice Smith  "}, [3]string{"deny", "display_name", "Alice Smith"}},
		{[3]string{"deny", "display_name", strings.Repeat("x", 128)}, [3]string{"deny", "display_name", strings.Repeat("x", 128)}},
		{[3]string{"deny", "user", "@" + strings.Repeat("a", 250) + ":hs"}, [3]string{"deny", "user", "@" + strings.Repeat("a", 250) + ":hs"}},
	}
	for _, c := range accepted {
		got, err := ValidateRule(c.in[0], c.in[1], c.in[2])
		if err != nil || got != (Rule{List: c.want[0], Kind: c.want[1], Value: c.want[2]}) {
			t.Errorf("%q: got %+v, %v", c.in, got, err)
		}
	}
	rejected := []struct {
		in     [3]string
		prefix string
	}{
		{[3]string{"block", "user", "@a:hs"}, "list:"},
		{[3]string{"", "user", "@a:hs"}, "list:"},
		{[3]string{"Allow", "user", "@a:hs"}, "list:"},
		{[3]string{"allow", "email", "a@b"}, "kind:"},
		{[3]string{"deny", "", "@a:hs"}, "kind:"},
		{[3]string{"allow", "display_name", "Alice"}, "kind:"},
		{[3]string{"allow", "user", ""}, "value:"},
		{[3]string{"allow", "user", "   "}, "value:"},
		{[3]string{"allow", "user", "@" + strings.Repeat("a", 252) + ":hs"}, "value:"},
		{[3]string{"allow", "user", "alice:hs"}, "value:"},
		{[3]string{"allow", "user", "@alice"}, "value:"},
		{[3]string{"allow", "user", "@:hs"}, "value:"},
		{[3]string{"allow", "user", "@al ice:hs"}, "value:"},
		{[3]string{"allow", "user", "@alice:h s"}, "value:"},
		{[3]string{"allow", "user", "@alice:"}, "value:"},
		{[3]string{"allow", "user", "@alice:hs\nx"}, "value:"},
		{[3]string{"allow", "user", "@alice:h\u00a0s"}, "value:"},
		{[3]string{"allow", "user", "@alice:h\x00s"}, "value:"},
		{[3]string{"allow", "facebook", "12a"}, "value:"},
		{[3]string{"allow", "facebook", strings.Repeat("1", 33)}, "value:"},
		{[3]string{"allow", "facebook", "-1"}, "value:"},
		{[3]string{"allow", "facebook", "\u0661\u0662"}, "value:"},
		{[3]string{"allow", "room", "#abc:hs"}, "value:"},
		{[3]string{"allow", "room", "foo"}, "value:"},
		{[3]string{"allow", "room", "!"}, "value:"},
		{[3]string{"allow", "room", "!a b"}, "value:"},
		{[3]string{"deny", "room", "!"}, "value:"},
		{[3]string{"allow", "room", "!:hs"}, "value:"},
		{[3]string{"allow", "alias", "!abc:hs"}, "value:"},
		{[3]string{"allow", "alias", "#abc"}, "value:"},
		{[3]string{"allow", "alias", "#a b:hs"}, "value:"},
		{[3]string{"deny", "display_name", ""}, "value:"},
		{[3]string{"deny", "display_name", strings.Repeat("x", 129)}, "value:"},
	}
	for _, c := range rejected {
		_, err := ValidateRule(c.in[0], c.in[1], c.in[2])
		if err == nil || !strings.HasPrefix(err.Error(), c.prefix) {
			t.Errorf("%q: error %v, want prefix %s", c.in, err, c.prefix)
		}
	}
}

func TestEvaluate_RoomLevelDecision(t *testing.T) {
	check(t, "no rules", Evaluate(roomOnly(), nil, "deny"), dflt())
	check(t, "room rule", Evaluate(roomOnly(), []Rule{rule(1, "allow", "room", room)}, "deny"), rl(1))
	check(t, "alias deny", Evaluate(roomOnly(), []Rule{rule(2, "deny", "alias", alias)}, "allow"), ruleDeny("alias", 2))
	// Sender rules play no part, even when sender fields are set without an id.
	stray := subj(func(s *Subject) { s.SenderID = "" })
	check(t, "stray allow", Evaluate(stray, []Rule{rule(3, "allow", "user", sender), rule(4, "allow", "facebook", fb)}, "deny"), dflt())
	senderDenies := []Rule{rule(5, "deny", "user", sender), rule(6, "deny", "facebook", fb), rule(7, "deny", "display_name", name)}
	check(t, "stray deny", Evaluate(stray, senderDenies, "allow"), Decision{Allowed: true, Source: SourceDefault})
	check(t, "stray deny, room allow", Evaluate(stray, append(senderDenies, rule(8, "allow", "room", room)), "deny"), rl(8))
}

func TestEvaluateAgentRoom_AllowedByRoomRule(t *testing.T) {
	for _, r := range []Rule{rule(1, "allow", "room", room), rule(2, "allow", "alias", alias)} {
		check(t, r.Kind, EvaluateAgentRoom(roomOnly(), nil, []Rule{r}, "deny"), rl(r.ID))
		check(t, r.Kind+" with member", EvaluateAgentRoom(roomOnly(), []Subject{member(sender, fb, name)}, []Rule{r}, "deny"), rl(r.ID))
	}
	check(t, "other room", EvaluateAgentRoom(roomOnly(), nil, []Rule{rule(3, "allow", "room", "!other:example.com")}, "deny"), dflt())
}

func TestEvaluateAgentRoom_AllowedViaMemberRule(t *testing.T) {
	group := roomOnly(func(s *Subject) { s.RoomKind = "group" })
	for _, r := range []Rule{rule(5, "allow", "facebook", fb), rule(6, "allow", "user", sender)} {
		// The room alone has no sender, so it is not allowed.
		check(t, "room alone", Evaluate(group, []Rule{r}, "deny"), dflt())
		check(t, "member", EvaluateAgentRoom(group, []Subject{member("@facebook_2:example.com", "2", "Bob"), member(sender, fb, name)}, []Rule{r}, "deny"), rl(r.ID))
	}
	check(t, "unruled member", EvaluateAgentRoom(group, []Subject{member("@facebook_2:example.com", "2", "Bob")}, []Rule{rule(5, "allow", "facebook", fb)}, "deny"), dflt())
	check(t, "default allow", EvaluateAgentRoom(group, []Subject{member(sender, fb, name)}, nil, "allow"), Decision{Allowed: true, Source: SourceDefault})
}

func TestEvaluateAgentRoom_DeniedMemberDenies(t *testing.T) {
	group := roomOnly(func(s *Subject) { s.RoomKind = "group" })
	friend := member("@facebook_2:example.com", "2", "Bob")
	members := []Subject{friend, member(sender, fb, name)}
	for _, r := range []Rule{rule(7, "deny", "user", sender), rule(8, "deny", "facebook", fb), rule(9, "deny", "display_name", strings.ToUpper(name))} {
		want := ruleDeny(r.Kind, r.ID)
		check(t, r.Kind+" default allow", EvaluateAgentRoom(group, members, []Rule{r}, "allow"), want)
		check(t, r.Kind+" room allow", EvaluateAgentRoom(group, members, []Rule{rule(1, "allow", "room", room), r}, "deny"), want)
		check(t, r.Kind+" member allow", EvaluateAgentRoom(group, members, []Rule{rule(2, "allow", "facebook", "2"), r}, "deny"), want)
	}
	both := []Rule{rule(9, "deny", "user", sender), rule(4, "deny", "facebook", "2")}
	check(t, "lowest id", EvaluateAgentRoom(group, []Subject{member(sender, fb, name), friend}, both, "allow"), ruleDeny("facebook", 4))
}

func TestEvaluateAgentRoom_NotAllowed(t *testing.T) {
	group := roomOnly(func(s *Subject) { s.RoomKind = "group" })
	unrelated := []Rule{rule(1, "allow", "facebook", "999"), rule(2, "deny", "facebook", "998")}
	check(t, "unrelated rules", EvaluateAgentRoom(group, []Subject{member(sender, fb, name)}, unrelated, "deny"), dflt())
	check(t, "nobody", EvaluateAgentRoom(group, nil, nil, "deny"), dflt())
	// Default allow does not make a room with nobody to talk to reachable.
	check(t, "nobody, default allow", EvaluateAgentRoom(group, nil, nil, "allow"), dflt())
	check(t, "nobody, user rule", EvaluateAgentRoom(group, nil, []Rule{rule(3, "allow", "user", sender)}, "allow"), dflt())
	check(t, "unknown default", EvaluateAgentRoom(group, []Subject{member(sender, fb, name)}, nil, "maybe"), dflt())
}

func TestEvaluateAgentRoom_RoomLevelRefusals(t *testing.T) {
	members := []Subject{member(sender, fb, name)}
	rules := []Rule{rule(1, "allow", "facebook", fb), rule(2, "allow", "room", room)}
	check(t, "infra", EvaluateAgentRoom(roomOnly(func(s *Subject) { s.RoomKind = "infrastructure" }), members, rules, "allow"), Decision{Reason: RoomInfrastructure, Source: SourceRoom})
	check(t, "encrypted", EvaluateAgentRoom(roomOnly(func(s *Subject) { s.Encrypted = true }), members, rules, "allow"), Decision{Reason: RoomEncrypted, Source: SourceRoom})
	for _, d := range []Rule{rule(3, "deny", "room", room), rule(4, "deny", "alias", alias)} {
		check(t, d.Kind, EvaluateAgentRoom(roomOnly(), members, append(append([]Rule{}, rules...), d), "allow"), ruleDeny(d.Kind, d.ID))
	}
}

func TestIsAdmin(t *testing.T) {
	admins := []string{"@facebook_1:example.com", "2"}
	for _, c := range []struct {
		user, fb string
		want     bool
	}{
		{"@facebook_1:example.com", "1", true}, {"@x:example.com", "2", true},
		{"@x:example.com", "1", false}, {"@x:example.com", "", false}, {"", "", false},
	} {
		if got := IsAdmin(c.user, c.fb, admins); got != c.want {
			t.Errorf("IsAdmin(%q, %q) = %v", c.user, c.fb, got)
		}
	}
	if IsAdmin("@x:example.com", "", []string{""}) || IsAdmin("", "", []string{""}) {
		t.Error("an empty admin entry admits nobody")
	}
}

// A rule without a number yet (id 0) still decides, and a numbered rule is the one that is named.
func TestEvaluate_RulesWithoutANumberCountAndComeAfterNumberedOnes(t *testing.T) {
	s := Subject{RoomID: "!a:example.com", RoomKind: "group"}
	rules := []Rule{rule(0, "deny", "room", "!a:example.com"), rule(5, "deny", "room", "!a:example.com")}
	check(t, "named rule", Evaluate(s, rules, "allow"), ruleDeny("room", 5))
	check(t, "a deny without a number blocks", Evaluate(s, []Rule{rule(0, "deny", "room", "!a:example.com"), rule(2, "allow", "room", "!a:example.com")}, "allow"), ruleDeny("room", 0))
	allowed := []Rule{rule(0, "allow", "room", "!a:example.com"), rule(9, "allow", "room", "!a:example.com")}
	check(t, "allow", Evaluate(s, allowed, "deny"), rl(9))
	check(t, "an allow without a number lets in", Evaluate(s, allowed[:1], "deny"), rl(0))
}
