package collection

import (
	"testing"
	"time"
)

func TestApplyDeliveryKeepsOnlyUnresolvedCandidates(t *testing.T) {
	t.Parallel()
	delivery := makeDelivery([]Candidate{
		{ExternalID: "one"}, {ExternalID: "two"}, {ExternalID: "three"}, {ExternalID: "four"},
	}, false)
	indexes := map[string]int{"one": 0, "two": 1, "three": 2, "four": 3}
	if err := delivery.record(indexes, []ImportResult{
		{ExternalID: "three", Status: "invalid"},
		{ExternalID: "two", Status: "error"},
		{ExternalID: "one", Status: "imported"},
	}); err != nil {
		t.Fatal(err)
	}
	pending, _ := delivery.pending(0, len(delivery.Entries))
	if len(pending) != 2 || pending[0].ExternalID != "two" || pending[1].ExternalID != "four" {
		t.Fatalf("unexpected pending candidates: %v", pending)
	}
	if delivery.Entries[0].Status != "imported" || delivery.Entries[2].Status != "invalid" {
		t.Fatal("terminal results were not saved")
	}
}

func TestDeliveryCheckpointStopsAtFirstUnresolvedMessage(t *testing.T) {
	t.Parallel()
	first := time.Unix(100, 0)
	second := time.Unix(200, 0)
	third := time.Unix(300, 0)
	delivery := makeDelivery([]Candidate{
		{ExternalID: "one", MessageID: 10, SourcePublishedAt: &first},
		{ExternalID: "two", MessageID: 15, SourcePublishedAt: &second},
		{ExternalID: "three", MessageID: 21, SourcePublishedAt: &third},
	}, false)
	indexes := map[string]int{"one": 0, "two": 1, "three": 2}
	if err := delivery.record(indexes, []ImportResult{
		{ExternalID: "one", Status: "invalid"},
		{ExternalID: "three", Status: "duplicate"},
	}); err != nil {
		t.Fatal(err)
	}
	if cp := delivery.checkpoint("channel"); cp.LastMessageID != 10 || !cp.LastPublishedAt.Equal(first) {
		t.Fatalf("checkpoint crossed an unresolved message: %+v", cp)
	}
	if err := delivery.record(map[string]int{"two": 1}, []ImportResult{{ExternalID: "two", Status: "imported"}}); err != nil {
		t.Fatal(err)
	}
	if cp := delivery.checkpoint("channel"); cp.LastMessageID != 21 || !cp.LastPublishedAt.Equal(third) {
		t.Fatalf("checkpoint did not advance after retry: %+v", cp)
	}
}

func TestDeliveryRejectsInvalidBatchResponsesBeforeRecording(t *testing.T) {
	t.Parallel()
	for _, invalid := range []ImportResult{
		{ExternalID: "outside", Status: "imported"},
		{ExternalID: "inside", Status: "unexpected"},
		{ExternalID: "inside", Status: "duplicate"},
	} {
		delivery := makeDelivery([]Candidate{{ExternalID: "inside"}}, false)
		err := delivery.record(map[string]int{"inside": 0}, []ImportResult{{ExternalID: "inside", Status: "imported"}, invalid})
		if err == nil || delivery.Entries[0].Status != "" {
			t.Fatalf("invalid result was recorded: %+v", invalid)
		}
	}
}

func TestDeliverySendsRepeatedSourceIdentityOnce(t *testing.T) {
	t.Parallel()
	delivery := makeDelivery([]Candidate{{ExternalID: "one"}, {ExternalID: "one"}}, false)
	pending, indexes := delivery.pending(0, len(delivery.Entries))
	if len(pending) != 1 || len(indexes) != 1 {
		t.Fatalf("repeated source identity should be sent once: %v", pending)
	}
}
