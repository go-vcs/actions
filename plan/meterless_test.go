package plan

// The package has no match without a meter: MatchesIn, GlobIn and FilterIn all
// take the EventMeter of the event. The tests that match ONE thing in
// isolation use these three spellings, which exist only in the test build and
// give each call the meter of the single event it is.

func (p *Plan) Matches(ev Event) (bool, error) {
	m := NewEventMeter(ev, p)
	defer m.Close()
	return p.MatchesIn(m, ev)
}

func (p *Plan) Glob(pattern, s string) (bool, error) {
	m := NewEventMeter(Event{Name: pattern + s}, p)
	defer m.Close()
	return p.GlobIn(m, pattern, s)
}

func (p *Plan) Filter(patterns []string, s string) (bool, error) {
	ev := Event{Name: s}
	for _, q := range patterns {
		ev.Name += q
	}
	m := NewEventMeter(ev, p)
	defer m.Close()
	return p.FilterIn(m, patterns, s)
}
