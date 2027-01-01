package station

import (
	"testing"
	"time"
)

func baseTime() time.Time { return time.Unix(1000, 0) }

func testSlot(id SlotID, track string, origin Origin) Slot {
	return Slot{
		ID:      id,
		TrackID: track,
		URI:     "http://example/" + track,
		Origin:  origin,
		Cue: CueSnapshot{
			EffectiveDuration: 180 * time.Second,
		},
	}
}

func TestFourProductStatesAndSelectionPlan(t *testing.T) {
	at := baseTime()
	m := NewMachine("s", Policy{PickOffAir: true, IdleGrace: 90 * time.Second})
	if plan := m.SelectionPlan(at); plan.Effective != AuthorityPicker || plan.DegradedReason != "" {
		t.Fatalf("pick_off_air idle plan = %+v", plan)
	}
	if got := m.ProductState(at); got != (ProductState{Pick: true, Listening: false}) {
		t.Fatalf("Pick+Idle product state = %+v", got)
	}
	m.SetListening(true, at)
	if got := m.ProductState(at); got != (ProductState{Pick: true, Listening: true}) {
		t.Fatalf("Pick+Listening product state = %+v", got)
	}

	m.SetListening(false, at.Add(time.Second))
	m.SetPolicy(Policy{PickOffAir: false, IdleGrace: 90 * time.Second})
	at = at.Add(2 * time.Second)
	if plan := m.SelectionPlan(at); plan.Effective != AuthorityRotation {
		t.Fatalf("rotation idle plan = %+v", plan)
	}
	if got := m.ProductState(at); got != (ProductState{Pick: false, Listening: false}) {
		t.Fatalf("NoPick+Idle product state = %+v", got)
	}

	m.SetListening(true, at)
	if plan := m.SelectionPlan(at); plan.Effective != AuthorityPicker {
		t.Fatalf("listening must request picker: %+v", plan)
	}
	m.RecordPickerFailure("models missing", at, time.Minute)
	plan := m.SelectionPlan(at)
	if plan.Effective != AuthorityRotation || plan.DegradedReason != "picker_failed" ||
		plan.Authority != AuthorityPicker {
		t.Fatalf("degraded listening plan = %+v", plan)
	}
	if got := m.ProductState(at); got != (ProductState{Pick: false, Listening: true}) {
		t.Fatalf("NoPick+Listening degraded product state = %+v", got)
	}
}

func TestDirectiveRequestsPickerAndSurvivesPickerFailure(t *testing.T) {
	at := baseTime()
	m := NewMachine("s", Policy{PickOffAir: false, IdleGrace: 90 * time.Second})
	m.SetDirective(&Directive{Generation: 7, Kind: "energy", Direction: "up", ReferenceID: "t0", Remaining: 2})
	plan := m.SelectionPlan(at)
	if plan.Effective != AuthorityPicker || !plan.DirectiveActive || plan.DirectiveGeneration != 7 {
		t.Fatalf("directive plan = %+v", plan)
	}
	m.RecordPickerFailure("temporary", at, time.Minute)
	plan = m.SelectionPlan(at)
	if plan.Effective != AuthorityRotation || plan.DegradedReason != "picker_failed" || !plan.DirectiveActive {
		t.Fatalf("degraded directive plan = %+v", plan)
	}
	if d := m.Directive(); d == nil || d.Remaining != 2 {
		t.Fatalf("failure consumed directive: %+v", d)
	}
	m.RecordPickerSuccess()
	slot := testSlot("s1", "t1", OriginDirective)
	slot.DirectiveGeneration = 7
	if _, err := m.CommitSlot(slot, at); err != nil {
		t.Fatal(err)
	}
	if d := m.Directive(); d == nil || d.Remaining != 1 {
		t.Fatalf("commit did not consume directive: %+v", d)
	}
}

func TestCancelRefundsDirectiveAndSelectionHistory(t *testing.T) {
	at := baseTime()
	m := NewMachine("s", Policy{})
	m.SetDirective(&Directive{Generation: 9, Kind: "style", ReferenceID: "t0", Remaining: 1})
	slot := testSlot("s1", "t1", OriginDirective)
	slot.DirectiveGeneration = 9
	if _, err := m.CommitSlot(slot, at); err != nil {
		t.Fatal(err)
	}
	if d := m.Directive(); d == nil || d.Remaining != 0 || d.Active() {
		t.Fatalf("directive after commit = %+v", d)
	}
	if err := m.CancelSlot("s1"); err != nil {
		t.Fatal(err)
	}
	if d := m.Directive(); d == nil || d.Remaining != 1 || !d.Active() {
		t.Fatalf("directive after cancel = %+v", d)
	}
	snap := m.Snapshot()
	if len(snap.PickerSelections()) != 0 {
		t.Fatalf("cancelled selection leaked into picker history: %+v", snap.PickerSelections())
	}
	if len(snap.AiringRecency()) != 0 {
		t.Fatalf("cancelled slot leaked into airing guards: %+v", snap.AiringRecency())
	}
}

func TestSkipKeepsHardGuardButRemovesSoftHistoryAndContext(t *testing.T) {
	at := baseTime()
	m := NewMachine("s", Policy{})
	slot := testSlot("s1", "t1", OriginPicker)
	if _, err := m.CommitSlot(slot, at); err != nil {
		t.Fatal(err)
	}
	if _, err := m.StartAiring("s1", at, true, false); err != nil {
		t.Fatal(err)
	}
	if err := m.MarkHeard("s1", at.Add(10*time.Second), 10*time.Second); err != nil {
		t.Fatal(err)
	}
	if err := m.MarkHeard("s1", at.Add(20*time.Second), 20*time.Second); err != nil {
		t.Fatal(err)
	}
	skipped, err := m.SkipCurrent(at.Add(30 * time.Second))
	if err != nil || skipped.ID != "s1" {
		t.Fatalf("SkipCurrent = %+v, %v", skipped, err)
	}
	snap := m.Snapshot()
	if len(snap.PickerSelections()) != 0 {
		t.Fatalf("skipped picker selection stayed in soft history: %+v", snap.PickerSelections())
	}
	if ctx := snap.AcousticContext(4); len(ctx) != 0 {
		t.Fatalf("skipped airing stayed in context: %+v", ctx)
	}
	if refs := snap.AiringRecency(); len(refs) != 1 || !refs[0].Skipped || refs[0].TrackID != "t1" {
		t.Fatalf("skipped airing left hard guards: %+v", refs)
	}
	if a := snap.Airings[0]; !a.Heard || a.FirstHeardOffset != 10*time.Second {
		t.Fatalf("first-heard evidence changed on repeat: %+v", a)
	}
}

func TestProjectionsSeparateHardGuardsPickerHistoryAndContext(t *testing.T) {
	at := baseTime()
	snapshot := Snapshot{
		Airings: []Airing{
			{SlotID: "a", TrackID: "ta", Origin: OriginPicker, StartedAt: at, EndedAt: at.Add(time.Minute), EndReason: EndCompleted},
			{SlotID: "b", TrackID: "tb", Origin: OriginRotation, StartedAt: at.Add(time.Minute), EndedAt: at.Add(2 * time.Minute), EndReason: EndCompleted, OffAir: true},
			{SlotID: "c", TrackID: "tc", Origin: OriginPicker, StartedAt: at.Add(2 * time.Minute), EndedAt: at.Add(3 * time.Minute), EndReason: EndSkipped, Skipped: true},
			{SlotID: "d", TrackID: "td", Origin: OriginRotation, StartedAt: at.Add(3 * time.Minute)},
		},
		Selections: []Selection{
			{SlotID: "a", TrackID: "ta", Origin: OriginPicker},
			{SlotID: "c", TrackID: "tc", Origin: OriginPicker},
			{SlotID: "e", TrackID: "te", Origin: OriginPicker, Cancelled: true},
			{SlotID: "f", TrackID: "tf", Origin: OriginDirective},
		},
		Current: &Slot{ID: "d", TrackID: "td", Origin: OriginRotation},
		Queued:  []Slot{{ID: "f", TrackID: "tf", Origin: OriginDirective}},
	}
	picks := snapshot.PickerSelections()
	if len(picks) != 2 || picks[0].SlotID != "a" || picks[1].SlotID != "f" {
		t.Fatalf("picker selections = %+v", picks)
	}
	refs := snapshot.AiringRecency()
	wantRefs := []SlotID{"a", "b", "c", "d", "f"}
	if len(refs) != len(wantRefs) {
		t.Fatalf("airing refs = %+v", refs)
	}
	for i, id := range wantRefs {
		if refs[i].SlotID != id {
			t.Fatalf("airing refs[%d] = %+v, want %s (all=%+v)", i, refs[i], id, refs)
		}
	}
	if refs[3].Origin != OriginRotation || !refs[4].Queued {
		t.Fatalf("refs lost origin/queue metadata: %+v", refs)
	}
	if !refs[1].OffAir || !refs[2].Skipped {
		t.Fatalf("refs lost off-air/skipped metadata: %+v", refs)
	}
	ctx := snapshot.AcousticContext(4)
	if len(ctx) != 3 || ctx[0].SlotID != "a" || ctx[1].SlotID != "b" || ctx[2].SlotID != "d" {
		t.Fatalf("context = %+v", ctx)
	}
	limited := snapshot.AcousticContext(2)
	if len(limited) != 2 || limited[0].SlotID != "b" || limited[1].SlotID != "d" {
		t.Fatalf("limited context = %+v", limited)
	}
}

func TestMarkHeardAndRepeatedStartAreIdempotent(t *testing.T) {
	at := baseTime()
	m := NewMachine("s", Policy{})
	if _, err := m.CommitSlot(testSlot("s1", "t1", OriginPicker), at); err != nil {
		t.Fatal(err)
	}
	if _, err := m.StartAiring("s1", at, false, true); err != nil {
		t.Fatal(err)
	}
	if err := m.MarkHeard("s1", at.Add(10*time.Second), 40*time.Second); err != nil {
		t.Fatal(err)
	}
	if err := m.MarkHeard("s1", at.Add(20*time.Second), 80*time.Second); err != nil {
		t.Fatal(err)
	}
	if _, err := m.StartAiring("s1", at.Add(30*time.Second), true, false); err != nil {
		t.Fatal(err)
	}
	snap := m.Snapshot()
	if len(snap.Airings) != 1 {
		t.Fatalf("repeated start created another airing: %+v", snap.Airings)
	}
	a := snap.Airings[0]
	if !a.Heard || a.FirstHeardOffset != 40*time.Second || !a.OffAir || a.Observed {
		t.Fatalf("airing mutated incorrectly: %+v", a)
	}
}

func TestGraceOverlayAndSelectorUseListeningImmediately(t *testing.T) {
	at := baseTime()
	m := NewMachine("s", Policy{PickOffAir: false, IdleGrace: 90 * time.Second})
	m.ObserveTransport(TransportAttached, "boot", "tok", "s1", at)
	m.SetListening(true, at)
	m.SetListening(false, at.Add(10*time.Second))
	// The listener is gone immediately for selection/product state, even while
	// the transport lease keeps the attached source alive during grace.
	if plan := m.SelectionPlan(at.Add(11 * time.Second)); plan.Effective != AuthorityRotation {
		t.Fatalf("grace still counted as listening: %+v", plan)
	}
	if got := m.ProductState(at.Add(11 * time.Second)); got.Listening {
		t.Fatalf("product state counted grace as listening: %+v", got)
	}
	if !m.DesiredAttached(at.Add(50 * time.Second)) {
		t.Fatal("attached transport dropped before grace expired")
	}
	if m.DesiredAttached(at.Add(101 * time.Second)) {
		t.Fatal("desired transport stayed attached after grace expired")
	}
	m.SetListening(true, at.Add(60*time.Second))
	if !m.DesiredAttached(at.Add(101 * time.Second)) {
		t.Fatal("returning listener did not renew attachment")
	}
}

func TestPickerRetryBackoff(t *testing.T) {
	at := baseTime()
	m := NewMachine("s", Policy{PickOffAir: false})
	m.SetListening(true, at)
	m.RecordPickerFailure("boom", at, time.Minute)
	if plan := m.SelectionPlan(at.Add(30 * time.Second)); plan.Effective != AuthorityRotation {
		t.Fatalf("picker retried before backoff: %+v", plan)
	}
	if plan := m.SelectionPlan(at.Add(time.Minute)); plan.Effective != AuthorityPicker {
		t.Fatalf("picker not retried after backoff: %+v", plan)
	}
}

func TestSettingsDoNotChangeCommittedSlot(t *testing.T) {
	at := baseTime()
	m := NewMachine("s", Policy{PickOffAir: true, IdleGrace: 90 * time.Second})
	slot := testSlot("s1", "t1", OriginPicker)
	slot.Cue.EffectiveDuration = 210 * time.Second
	if _, err := m.CommitSlot(slot, at); err != nil {
		t.Fatal(err)
	}
	m.SetPolicy(Policy{PickOffAir: false, IdleGrace: 10 * time.Second})
	got, ok := m.Slot("s1")
	if !ok || got.Cue.EffectiveDuration != 210*time.Second || got.Origin != OriginPicker {
		t.Fatalf("slot mutated with policy: %+v", got)
	}
}

func TestTimedHoldAttachesWithoutFakingListeningAndClearsOnDemand(t *testing.T) {
	at := baseTime()
	m := NewMachine("s", Policy{PickOffAir: false, IdleGrace: 90 * time.Second})
	m.SetHoldTimed("start", at, at.Add(90*time.Second))
	if !m.DesiredAttached(at) {
		t.Fatal("warm start hold did not desire attachment")
	}
	if plan := m.SelectionPlan(at); plan.Effective != AuthorityRotation {
		t.Fatalf("warm start hold granted picker authority: %+v", plan)
	}
	if product := m.ProductState(at); product.Listening || product.Pick {
		t.Fatalf("warm start hold faked product state: %+v", product)
	}
	m.ObserveTransport(TransportAttached, "boot", "tok", "s", at)
	m.SetListening(true, at.Add(time.Second))
	if m.Demand().Hold {
		t.Fatalf("real listener demand did not clear timed hold: %+v", m.Demand())
	}
	m.SetListening(false, at.Add(2*time.Second))
	if m.Demand().GraceTill.IsZero() || !m.DesiredAttached(at.Add(3*time.Second)) {
		t.Fatalf("grace after listening did not keep transport: %+v", m.Demand())
	}
	other := NewMachine("s", Policy{PickOffAir: false, IdleGrace: 90 * time.Second})
	other.SetHoldTimed("start", at, at.Add(90*time.Second))
	if other.DesiredAttached(at.Add(91 * time.Second)) {
		t.Fatalf("expired hold still desired attachment: %+v", other.Demand())
	}
	if plan := other.SelectionPlan(at.Add(91 * time.Second)); plan.Effective != AuthorityRotation {
		t.Fatalf("expired hold selection plan = %+v", plan)
	}
}

func TestDesiredCodecsCombinesHoldAndListenerHints(t *testing.T) {
	at := baseTime()
	m := NewMachine("s", Policy{PickOffAir: false, IdleGrace: 90 * time.Second, Codecs: []string{"mp3", "opus", "flac"}})
	if codecs, specified := m.DesiredCodecs(); specified || len(codecs) != 3 {
		t.Fatalf("unmanaged codecs = %v specified=%v", codecs, specified)
	}
	m.SetHoldTimedCodec("start", "opus", at, at.Add(90*time.Second))
	codecs, specified := m.DesiredCodecs()
	if !specified || len(codecs) != 1 || codecs[0] != "opus" {
		t.Fatalf("hold codec = %v specified=%v", codecs, specified)
	}
	m.AddCodecDemand("mp3", 1)
	codecs, _ = m.DesiredCodecs()
	if len(codecs) != 2 || codecs[0] != "mp3" || codecs[1] != "opus" {
		t.Fatalf("hold+listener codecs = %v", codecs)
	}
	m.SetListening(true, at.Add(time.Second))
	m.AddCodecDemand("mp3", -1)
	if codecs, specified := m.DesiredCodecs(); specified || len(codecs) != 3 {
		t.Fatalf("after clearing hints = %v specified=%v", codecs, specified)
	}
}
