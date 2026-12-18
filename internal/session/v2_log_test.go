package session

import "testing"

func TestV2LogWatermarkStartsAtFirstLegacyMutation(t *testing.T) {
	store := newV2ReadTestStore(t)
	ctx := t.Context()

	if sequence, err := store.V2LogWatermark(ctx, "ses_a"); err != nil || sequence != nil {
		t.Fatalf("V1-only session watermark = %v, %v", sequence, err)
	}
	events, err := store.SelectV2Model(ctx, "ses_a", V2ModelRef{ID: "scripted", ProviderID: "fixture"})
	if err != nil || len(events) != 1 || events[0].Sequence != 0 {
		t.Fatalf("first V2 message = %+v, %v", events, err)
	}
	if sequence, err := store.V2LogWatermark(ctx, "ses_a"); err != nil || sequence == nil || *sequence != 0 {
		t.Fatalf("first V2 watermark = %v, %v", sequence, err)
	}
	fork, err := store.ForkV2(ctx, "ses_a", nil)
	if err != nil {
		t.Fatal(err)
	}
	if sequence, err := store.V2LogWatermark(ctx, fork.Session.ID); err != nil || sequence == nil || *sequence != 1 {
		t.Fatalf("fork watermark = %v, %v, want 1 after the notice", sequence, err)
	}

	for want, title := range []string{"First V2 rename", "Second V2 rename"} {
		events, err := store.UpdateV2(ctx, "ses_c", V2Patch{Title: &title})
		if err != nil || len(events) != 1 || events[0].Sequence != int64(want) {
			t.Fatalf("rename events = %+v, %v, want sequence %d", events, err, want)
		}
	}
}
