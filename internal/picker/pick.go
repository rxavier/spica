package picker

import "github.com/rxavier/spica/internal/model"

// Pick is what one pick chose, with the diagnostics the console logs.
type Pick struct {
	Track         *model.Track
	Reason        string
	Strategy      string
	Coverage      *float64
	Score         *float64
	Post          *float64
	Ceiling       *float64
	Year          *int
	PenaltyDetail map[string]float64
	YearEscape    bool
	StyleEscape   bool
	ArtistRank    *int
	Candidates    int
	Penalties     []string
	Top           []map[string]any
	// DirectiveApplied records that an admin directive filtered this pick.
	DirectiveApplied bool
	// DirectiveGeneration identifies the persisted directive generation this
	// pick applied.
	DirectiveGeneration int64
	// DirectiveUnusable reports that an active directive referenced missing
	// feature data and was ignored for this pick.
	DirectiveUnusable bool
	// ResetStyleAnchor asks Advance to replace a style anchor that no longer
	// resolves in the current embedding store.
	ResetStyleAnchor bool
}

// Detail is the pick-log detail object (omitting nil values as Python does).
func (p *Pick) Detail() map[string]any {
	out := map[string]any{}
	put := func(key string, value any, include bool) {
		if include {
			out[key] = value
		}
	}
	put("strategy", p.Strategy, p.Strategy != "")
	if p.Coverage != nil {
		out["coverage"] = *p.Coverage
	}
	if p.Score != nil {
		out["score"] = *p.Score
	}
	if p.Post != nil {
		out["post"] = *p.Post
	}
	if p.Ceiling != nil {
		out["ceiling"] = *p.Ceiling
	}
	if p.Year != nil {
		out["year"] = *p.Year
	}
	if len(p.PenaltyDetail) > 0 {
		out["penalty_detail"] = p.PenaltyDetail
	}
	if p.YearEscape {
		out["year_escape"] = true
	}
	if p.StyleEscape {
		out["style_escape"] = true
	}
	if p.ArtistRank != nil {
		out["artist_rank"] = *p.ArtistRank
	}
	if p.DirectiveGeneration != 0 {
		out["directive_generation"] = p.DirectiveGeneration
	}
	if p.ResetStyleAnchor {
		out["reset_style_anchor"] = true
	}
	out["candidates"] = p.Candidates
	penalties := p.Penalties
	if penalties == nil {
		penalties = []string{}
	}
	out["penalties"] = penalties
	top := p.Top
	if top == nil {
		top = []map[string]any{}
	}
	out["top"] = top
	return out
}
