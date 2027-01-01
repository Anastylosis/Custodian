package ledger

import (
	"context"
	"testing"
)

func TestAnswersAndBases(t *testing.T) {
	l := auditLedger(t)
	ctx := context.Background()
	one := BoxAnswer{Kind: "video", ID: "1", Endpoint: "https://a.example", EntryID: "A", Found: true, Answer: "one"}
	get := func() BoxAnswer {
		t.Helper()
		all, err := l.Answers(ctx)
		if err != nil || len(all) != 1 {
			t.Fatalf("%v %v", all, err)
		}
		return all[0]
	}
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	must(l.PutAnswers(ctx, []BoxAnswer{one}))
	if a := get(); a.Base != "" || a.Answer != "one" || a.AskedAt == "" {
		t.Errorf("%+v", a)
	}
	one.Base = "one"
	must(l.PutBases(ctx, []BoxAnswer{one}))
	one.Answer = "two"
	must(l.PutAnswers(ctx, []BoxAnswer{one}))
	if a := get(); a.Base != "one" || a.Answer != "two" {
		t.Errorf("a new answer: %+v", a)
	}
	// A base for a link that is no longer there is not kept, nor is the old one.
	other := one
	other.EntryID, other.Base = "B", "else"
	must(l.PutBases(ctx, []BoxAnswer{other}))
	if a := get(); a.Base != "one" {
		t.Errorf("another entry's base: %+v", a)
	}
	must(l.PutAnswers(ctx, []BoxAnswer{other}))
	if a := get(); a.Base != "" || a.EntryID != "B" {
		t.Errorf("another entry: %+v", a)
	}
}
