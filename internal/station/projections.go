package station

// Snapshot is the immutable input to pure picker/guard projections.
type Snapshot struct {
	Airings    []Airing
	Selections []Selection
	Current    *Slot
	Queued     []Slot
}

// AiringRef is one entry in the hard-guard recency window.
type AiringRef struct {
	SlotID  SlotID
	TrackID string
	Origin  Origin
	OffAir  bool
	Skipped bool
	Queued  bool
}

// PickerSelections returns committed picker and directive selections that have
// not been cancelled before start or skipped after airing. Rotation slots are
// never included. Ordering is selection order.
func (s Snapshot) PickerSelections() []Selection {
	skipped := make(map[SlotID]bool, len(s.Airings))
	for _, a := range s.Airings {
		if a.Skipped {
			skipped[a.SlotID] = true
		}
	}
	out := make([]Selection, 0, len(s.Selections))
	for _, sel := range s.Selections {
		if !sel.Origin.IsPickerOrigin() || sel.Cancelled || skipped[sel.SlotID] {
			continue
		}
		out = append(out, sel)
	}
	return out
}

// AiringRecency returns all logically started airings in chronological order,
// including rotation, off-air and aired-then-skipped slots, followed by the
// current slot and committed queued slots that have not started. Cancelled
// slots that never started are absent.
func (s Snapshot) AiringRecency() []AiringRef {
	seen := make(map[SlotID]bool, len(s.Airings)+len(s.Queued)+1)
	out := make([]AiringRef, 0, len(s.Airings)+len(s.Queued)+1)
	add := func(ref AiringRef) {
		if ref.SlotID == "" || seen[ref.SlotID] {
			return
		}
		seen[ref.SlotID] = true
		out = append(out, ref)
	}
	for _, a := range s.Airings {
		add(AiringRef{
			SlotID:  a.SlotID,
			TrackID: a.TrackID,
			Origin:  a.Origin,
			OffAir:  a.OffAir,
			Skipped: a.Skipped,
		})
	}
	if s.Current != nil {
		add(AiringRef{
			SlotID:  s.Current.ID,
			TrackID: s.Current.TrackID,
			Origin:  s.Current.Origin,
		})
	}
	for _, q := range s.Queued {
		add(AiringRef{
			SlotID:  q.ID,
			TrackID: q.TrackID,
			Origin:  q.Origin,
			Queued:  true,
		})
	}
	return out
}

// AcousticContext returns up to limit of the most recent contiguous non-skipped
// airings, oldest first, regardless of origin. Skipped airings are omitted and
// the chain closes over them.
func (s Snapshot) AcousticContext(limit int) []Airing {
	if limit <= 0 {
		return nil
	}
	out := make([]Airing, 0, limit)
	for i := len(s.Airings) - 1; i >= 0 && len(out) < limit; i-- {
		a := s.Airings[i]
		if a.Skipped || a.TrackID == "" {
			continue
		}
		out = append(out, a)
	}
	for i, j := 0, len(out)-1; i < j; i, j = i+1, j-1 {
		out[i], out[j] = out[j], out[i]
	}
	return out
}
