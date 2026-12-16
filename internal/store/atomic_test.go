package store_test

import (
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"

	"github.com/javimosch/bkn/internal/store"
)

func patchSetup(t *testing.T) (*store.Store, store.Ref, string) {
	t.Helper()
	st := newStore(t)
	r := ref(t, "app/runs")
	if _, err := st.EnsureCollection(r, nil); err != nil {
		t.Fatalf("EnsureCollection: %v", err)
	}
	rec, err := st.Put(r, "", map[string]any{"status": "queued", "tries": float64(0), "log": ""})
	if err != nil {
		t.Fatalf("Put: %v", err)
	}
	return st, r, rec["id"].(string)
}

func TestIncrementAppendPushAndSetIfEmpty(t *testing.T) {
	st, ref, id := patchSetup(t)

	rec, err := st.Patch(ref, id, map[string]any{
		"tries":  map[string]any{"$inc": float64(1)},
		"log":    map[string]any{"$append": "started\n"},
		"stages": map[string]any{"$push": "build"},
		"worker": map[string]any{"$setIfEmpty": "w1"},
	})
	if err != nil {
		t.Fatalf("Patch: %v", err)
	}
	if rec["tries"] != float64(1) {
		t.Errorf("tries = %v, want 1", rec["tries"])
	}
	if rec["log"] != "started\n" {
		t.Errorf("log = %q", rec["log"])
	}
	if got := rec["stages"].([]any); len(got) != 1 || got[0] != "build" {
		t.Errorf("stages = %v, want [build]", got)
	}
	if rec["worker"] != "w1" {
		t.Errorf("worker = %v, want w1", rec["worker"])
	}

	// Applied again they accumulate, except $setIfEmpty which now has a value.
	rec, err = st.Patch(ref, id, map[string]any{
		"tries":  map[string]any{"$inc": float64(2)},
		"log":    map[string]any{"$append": "done\n"},
		"stages": map[string]any{"$push": "test"},
		"worker": map[string]any{"$setIfEmpty": "w2"},
	})
	if err != nil {
		t.Fatalf("Patch: %v", err)
	}
	if rec["tries"] != float64(3) {
		t.Errorf("tries = %v, want 3", rec["tries"])
	}
	if rec["log"] != "started\ndone\n" {
		t.Errorf("log = %q, want both lines", rec["log"])
	}
	if got := rec["stages"].([]any); len(got) != 2 {
		t.Errorf("stages = %v, want two", got)
	}
	if rec["worker"] != "w1" {
		t.Errorf("worker = %v, want the first claim to stand", rec["worker"])
	}
}

// The point of the operators: concurrent patches must all land. The old
// read-merge-write kept whichever write finished last.
func TestConcurrentIncrementsDoNotLoseUpdates(t *testing.T) {
	st, ref, id := patchSetup(t)

	const writers = 16
	var wg sync.WaitGroup
	errs := make(chan error, writers)
	for i := 0; i < writers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if _, err := st.Patch(ref, id, map[string]any{"tries": map[string]any{"$inc": float64(1)}}); err != nil {
				errs <- err
			}
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatalf("concurrent Patch: %v", err)
	}

	rec, err := st.Get(ref, id)
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	if rec["tries"] != float64(writers) {
		t.Errorf("tries = %v after %d concurrent increments, want %d (updates were lost)",
			rec["tries"], writers, writers)
	}
}

// Two patches of different fields must both survive.
func TestConcurrentPatchesOfDifferentFieldsBothSurvive(t *testing.T) {
	st, ref, id := patchSetup(t)

	var wg sync.WaitGroup
	for i, f := range []map[string]any{
		{"status": "running"},
		{"log": map[string]any{"$append": "x"}},
	} {
		wg.Add(1)
		go func(i int, fields map[string]any) {
			defer wg.Done()
			if _, err := st.Patch(ref, id, fields); err != nil {
				t.Errorf("patch %d: %v", i, err)
			}
		}(i, f)
	}
	wg.Wait()

	rec, _ := st.Get(ref, id)
	if rec["status"] != "running" {
		t.Errorf("status = %v, want running (lost update)", rec["status"])
	}
	if rec["log"] != "x" {
		t.Errorf("log = %v, want x (lost update)", rec["log"])
	}
}

func TestPreconditions(t *testing.T) {
	st, ref, id := patchSetup(t)

	// A guard that holds lets the write through.
	if _, err := st.PatchWith(ref, id, map[string]any{"status": "running"},
		store.PatchOptions{If: map[string]string{"status": "queued"}}); err != nil {
		t.Fatalf("precondition that holds: %v", err)
	}

	// The same guard now fails, and nothing is written.
	_, err := st.PatchWith(ref, id, map[string]any{"status": "done"},
		store.PatchOptions{If: map[string]string{"status": "queued"}})
	if !errors.Is(err, store.ErrPrecondition) {
		t.Fatalf("stale guard = %v, want ErrPrecondition", err)
	}
	rec, _ := st.Get(ref, id)
	if rec["status"] != "running" {
		t.Errorf("a failed precondition wrote anyway: status = %v", rec["status"])
	}

	// --if-absent claims a field exactly once, which is how a worker takes a job.
	if _, err := st.PatchWith(ref, id, map[string]any{"worker": "w1"},
		store.PatchOptions{IfAbsent: []string{"worker"}}); err != nil {
		t.Fatalf("claiming an absent field: %v", err)
	}
	_, err = st.PatchWith(ref, id, map[string]any{"worker": "w2"},
		store.PatchOptions{IfAbsent: []string{"worker"}})
	if !errors.Is(err, store.ErrPrecondition) {
		t.Fatalf("second claim = %v, want ErrPrecondition", err)
	}
}

// Exactly one of many contenders may claim a job. This is the store-level
// equivalent of cron's claim(), which had to be hand-written in SQL.
func TestOnlyOneClaimantWins(t *testing.T) {
	st, ref, id := patchSetup(t)

	const contenders = 12
	var wg sync.WaitGroup
	won := make(chan string, contenders)
	for i := 0; i < contenders; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			_, err := st.PatchWith(ref, id, map[string]any{"worker": fmt.Sprintf("w%d", i)},
				store.PatchOptions{IfAbsent: []string{"worker"}})
			if err == nil {
				won <- fmt.Sprintf("w%d", i)
			} else if !errors.Is(err, store.ErrPrecondition) && !errors.Is(err, store.ErrConcurrent) {
				t.Errorf("unexpected error: %v", err)
			}
		}(i)
	}
	wg.Wait()
	close(won)
	if n := len(won); n != 1 {
		t.Errorf("%d contenders claimed the job, want exactly 1", n)
	}
}

func TestOperatorTypeErrors(t *testing.T) {
	st, ref, id := patchSetup(t)
	cases := map[string]map[string]any{
		"$inc on a string":    {"status": map[string]any{"$inc": float64(1)}},
		"$append on a number": {"tries": map[string]any{"$append": "x"}},
		"$inc with a string":  {"tries": map[string]any{"$inc": "one"}},
		"$push on a string":   {"log": map[string]any{"$push": "x"}},
	}
	for name, fields := range cases {
		if _, err := st.Patch(ref, id, fields); !errors.Is(err, store.ErrOperandType) {
			t.Errorf("%s = %v, want ErrOperandType", name, err)
		}
	}
	if _, err := st.Patch(ref, id, map[string]any{"tries": map[string]any{"$nope": 1}}); !errors.Is(err, store.ErrBadOperator) {
		t.Errorf("unknown operator = %v, want ErrBadOperator", err)
	}
}

// A plain object is still a plain value; only a single $-prefixed key is an
// operator. Documents that legitimately hold objects must not change meaning.
func TestPlainObjectsAreNotOperators(t *testing.T) {
	st, ref, id := patchSetup(t)
	meta := map[string]any{"region": "eu", "tier": "gold"}
	rec, err := st.Patch(ref, id, map[string]any{"meta": meta})
	if err != nil {
		t.Fatalf("Patch: %v", err)
	}
	got, ok := rec["meta"].(map[string]any)
	if !ok || got["region"] != "eu" || got["tier"] != "gold" {
		t.Errorf("meta = %v, want the object stored verbatim", rec["meta"])
	}
}

// The Mongo shape {"$inc":{"tries":1}} must fail typed and leave the record
// untouched, rather than storing a literal "$inc" field.
func TestTopLevelOperatorRejected(t *testing.T) {
	st, ref, id := patchSetup(t)
	for _, op := range []string{"$inc", "$set", "$append", "$push", "$setIfEmpty"} {
		_, err := st.Patch(ref, id, map[string]any{op: map[string]any{"tries": float64(2)}})
		var topOp *store.TopLevelOperatorError
		if !errors.Is(err, store.ErrBadPatch) || !errors.As(err, &topOp) || topOp.Key != op {
			t.Fatalf("%s: err = %v, want TopLevelOperatorError", op, err)
		}
	}
	_, err := st.Patch(ref, id, map[string]any{"$inc": map[string]any{"tries": float64(2)}})
	var topOp *store.TopLevelOperatorError
	errors.As(err, &topOp)
	if got, want := topOp.Suggestion(), `{"tries":{"$inc":2}}`; got != want {
		t.Errorf("Suggestion = %s, want %s", got, want)
	}
	rec, err := st.Get(ref, id)
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	for k := range rec {
		if strings.HasPrefix(k, "$") {
			t.Errorf("record grew field %q", k)
		}
	}
	if rec["tries"] != float64(0) {
		t.Errorf("tries = %v, want 0", rec["tries"])
	}
}

func TestOperatorErrorsUseJSONTypeNames(t *testing.T) {
	st, ref, id := patchSetup(t)
	cases := []struct {
		name  string
		patch map[string]any
		want  string
	}{
		{"inc null", map[string]any{"tries": map[string]any{"$inc": nil}}, "got null"},
		{"inc object", map[string]any{"tries": map[string]any{"$inc": map[string]any{"$inc": float64(1)}}}, "got object"},
		{"append on array", map[string]any{"stages": map[string]any{"$append": "b"}}, "on a field of type array"},
		{"append on number", map[string]any{"tries": map[string]any{"$append": "b"}}, "on a field of type number"},
		{"inc on string", map[string]any{"status": map[string]any{"$inc": float64(1)}}, "on a field of type string"},
	}
	if _, err := st.Patch(ref, id, map[string]any{"stages": map[string]any{"$push": "a"}}); err != nil {
		t.Fatal(err)
	}
	for _, c := range cases {
		_, err := st.Patch(ref, id, c.patch)
		if !errors.Is(err, store.ErrOperandType) {
			t.Fatalf("%s: err = %v, want ErrOperandType", c.name, err)
		}
		msg := err.Error()
		if !strings.Contains(msg, c.want) {
			t.Errorf("%s: %q lacks %q", c.name, msg, c.want)
		}
		for _, leak := range []string{"interface {}", "<nil>", "float64", "map[", "[]"} {
			if strings.Contains(msg, leak) {
				t.Errorf("%s: %q leaks Go type %q", c.name, msg, leak)
			}
		}
	}
}

func TestIncOverflowIsItsOwnError(t *testing.T) {
	st, ref, id := patchSetup(t)
	if _, err := st.Patch(ref, id, map[string]any{"tries": map[string]any{"$inc": 1e308}}); err != nil {
		t.Fatal(err)
	}
	_, err := st.Patch(ref, id, map[string]any{"tries": map[string]any{"$inc": 1e308}})
	if !errors.Is(err, store.ErrOverflow) || !strings.Contains(err.Error(), "overflow") {
		t.Fatalf("err = %v, want ErrOverflow", err)
	}
	if errors.Is(err, store.ErrBadDoc) {
		t.Error("overflow must not report as a bad document")
	}
}

// An operator object with extra keys must fail typed and never be stored as a
// literal, while plain objects (even with nested $ keys) remain plain values.
func TestMixedOperatorObjectRejected(t *testing.T) {
	st, ref, id := patchSetup(t)
	bad := []map[string]any{
		{"$inc": 1.0, "note": "hi"},
		{"$inc": 1.0, "$set": 5.0},
		{"$push": 1.0, "$inc": 1.0},
		{"$set": 1.0, "$unset": 2.0},
	}
	for _, v := range bad {
		_, err := st.Patch(ref, id, map[string]any{"count": v})
		var me *store.MixedOperatorError
		if !errors.Is(err, store.ErrBadOperator) || !errors.As(err, &me) || me.Field != "count" || len(me.Keys) != 2 {
			t.Fatalf("%v: err = %v, want MixedOperatorError", v, err)
		}
	}
	rec, err := st.Get(ref, id)
	if err != nil {
		t.Fatal(err)
	}
	if m, ok := rec["count"].(map[string]any); ok {
		t.Fatalf("count stored literally: %v", m)
	}
	for _, v := range []any{
		map[string]any{"meta": map[string]any{"$ref": "x"}, "n": 1.0},
		map[string]any{"a": map[string]any{"$inc": 1.0, "b": 2.0}, "z": 1.0},
	} {
		if _, err := st.Patch(ref, id, map[string]any{"plain": v}); err != nil {
			t.Errorf("plain nested %v rejected: %v", v, err)
		}
	}
}

func TestPreconditionTypedCompare(t *testing.T) {
	st := newStore(t)
	r := ref(t, "app/typed")
	if _, err := st.EnsureCollection(r, nil); err != nil {
		t.Fatal(err)
	}
	doc := map[string]any{"name": nil, "empty": "", "count": float64(10), "on": true, "code": "10", "s": "open"}
	if _, err := st.Put(r, "a", doc); err != nil {
		t.Fatal(err)
	}
	cases := []struct {
		field, want string
		ok          bool
	}{
		{"name", "null", true}, {"name", "", false},
		{"empty", "", true}, {"empty", "null", false},
		{"count", "10", true}, {"count", "10.0", true}, {"count", "1e1", true}, {"count", "11", false}, {"count", "abc", false},
		{"on", "true", true}, {"on", "True", false}, {"on", "false", false},
		{"code", "10", true}, {"code", `"10"`, true}, {"code", `"11"`, false},
		{"s", "open", true}, {"s", `"open"`, true},
		{"missing", "null", false}, {"missing", "", false},
	}
	for _, c := range cases {
		_, err := st.PatchWith(r, "a", map[string]any{"y": 1},
			store.PatchOptions{If: map[string]string{c.field: c.want}})
		if got := err == nil; got != c.ok {
			t.Errorf("--if %s=%s: ok=%v want %v (%v)", c.field, c.want, got, c.ok, err)
		}
	}
	// --where null matches a stored null (and a missing field).
	f, _ := store.ParseFilter("name=null")
	if n, err := st.Count(r, []store.Filter{f}); err != nil || n != 1 {
		t.Errorf("where name=null count = %d, %v", n, err)
	}
	f, _ = store.ParseFilter("name!=null")
	if n, _ := st.Count(r, []store.Filter{f}); n != 0 {
		t.Errorf("where name!=null count = %d", n)
	}
}
