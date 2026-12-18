package manager

import (
	"strings"
	"time"
)

// phases records how long each step of a spawn takes, so the log shows where a
// cold start's time goes. Phases run back to back: begin closes the one before.
type phases struct {
	start time.Time
	last  time.Time
	cur   string
	parts []string
}

func startPhases() *phases {
	now := time.Now()
	return &phases{start: now, last: now}
}

// begin closes the running phase and starts the next one.
func (p *phases) begin(name string) {
	p.close()
	p.cur = name
}

func (p *phases) close() {
	now := time.Now()
	if p.cur != "" {
		p.parts = append(p.parts, p.cur+"="+roundDur(now.Sub(p.last)))
	}
	p.cur, p.last = "", now
}

// finish closes the running phase and returns its name (the phase a failed
// spawn stopped in) and the summary, e.g. "total=41.2s checkout=2.1s up=9s".
func (p *phases) finish() (last, summary string) {
	last = p.cur
	p.close()
	all := append([]string{"total=" + roundDur(p.last.Sub(p.start))}, p.parts...)
	return last, strings.Join(all, " ")
}

func roundDur(d time.Duration) string {
	return d.Round(time.Millisecond).String()
}
