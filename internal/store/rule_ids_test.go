package store_test

import (
	"sync"
	"testing"

	"github.com/szymonrychu/any-agents-matrix-connector/internal/store"
	"github.com/szymonrychu/any-agents-matrix-connector/internal/store/storetest"
)

func number(t *testing.T, db store.DB, uid string) int64 {
	t.Helper()
	n, err := store.RuleNumber(t.Context(), db, uid)
	if err != nil {
		t.Fatal(err)
	}
	return n
}

func TestRuleNumber_IsTheSameForTheSameObject(t *testing.T) {
	db := storetest.New(t)
	first := number(t, db, "uid-1")
	if again := number(t, db, "uid-1"); again != first {
		t.Errorf("second call = %d, want %d", again, first)
	}
	if other := number(t, db, "uid-2"); other == first {
		t.Errorf("two objects got the number %d", other)
	}
}

func TestRuleNumber_ANewObjectOfTheSameRuleGetsANewNumber(t *testing.T) {
	db := storetest.New(t)
	old := number(t, db, "uid-of-the-deleted-rule")
	if fresh := number(t, db, "uid-of-the-created-again-rule"); fresh <= old {
		t.Errorf("number %d is not above %d", fresh, old)
	}
}

func TestRuleNumber_TwoCallersAtOnceAgree(t *testing.T) {
	db := storetest.New(t)
	const callers = 8
	got := make([]int64, callers)
	var wg sync.WaitGroup
	for i := range callers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			n, err := store.RuleNumber(t.Context(), db, "uid-shared")
			if err != nil {
				t.Error(err)
			}
			got[i] = n
		}()
	}
	wg.Wait()
	for _, n := range got {
		if n == 0 || n != got[0] {
			t.Fatalf("numbers = %v, want one number for all", got)
		}
	}
	var rows int
	if err := db.QueryRow(t.Context(), "SELECT count(*) FROM access_rule_ids").Scan(&rows); err != nil || rows != 1 {
		t.Errorf("rows = %d, %v, want 1", rows, err)
	}
}

// The numbers of access_rules are on the page and in the history: a new number must be above every
// one that table ever gave, also of rules that were deleted since.
func TestRuleNumber_StartsAboveEveryNumberOfAccessRules(t *testing.T) {
	url := storetest.EmptyURL(t)
	if err := store.Migrate(t.Context(), url); err != nil {
		t.Fatal(err)
	}
	pool, err := store.Open(t.Context(), url)
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	// Back to the schema before the migration, as a database of the release before this one.
	exec(t, pool, "DROP TABLE alerts, access_rule_ids, config_migration")
	exec(t, pool, "DELETE FROM goose_db_version WHERE version_id IN (3, 4, 5, 6)")
	createOldTables(t, pool)
	var last int64
	for _, v := range []string{"!1:example.com", "!2:example.com", "!3:example.com"} {
		last = scalar[int64](t, pool, "INSERT INTO access_rules (list, kind, value) VALUES ('allow', 'room', $1) RETURNING id", v)
	}
	exec(t, pool, "DELETE FROM access_rules")
	if err := store.Migrate(t.Context(), url); err != nil {
		t.Fatal(err)
	}
	if n := number(t, pool, "uid-first"); n <= last {
		t.Errorf("first number = %d, want above %d (the highest that access_rules gave)", n, last)
	}
}

func TestRuleNumber_AnEmptyAccessRulesTableStartsAtOne(t *testing.T) {
	db := storetest.New(t)
	if n := number(t, db, "uid-first"); n != 1 {
		t.Errorf("first number = %d, want 1", n)
	}
}

func TestRuleObjectUID_IsTheWayBack(t *testing.T) {
	db := storetest.New(t)
	n := number(t, db, "uid-1")
	uid, ok, err := store.RuleObjectUID(t.Context(), db, n)
	if err != nil || !ok || uid != "uid-1" {
		t.Errorf("uid = %q, %v, %v", uid, ok, err)
	}
	if _, ok, err := store.RuleObjectUID(t.Context(), db, n+100); err != nil || ok {
		t.Errorf("a number that was never given: %v, %v", ok, err)
	}
}

// Asking again for a number that is given does not use up a number.
func TestRuleNumber_AskingAgainUsesNoNumber(t *testing.T) {
	db := storetest.New(t)
	first := number(t, db, "uid-1")
	for range 3 {
		number(t, db, "uid-1")
	}
	if next := number(t, db, "uid-2"); next != first+1 {
		t.Errorf("next number = %d, want %d: no gaps without a race", next, first+1)
	}
}
