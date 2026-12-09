package supervisor

import (
	"github.com/ravistakumar/jackstay/engine"
	"github.com/ravistakumar/jackstay/internal/scrub"
)

// scrubSink replaces the run's env.secret values in the text an
// observation carries before the engine journals it. Blobs are scrubbed
// before they are put, and tool-call arguments as they are read from the
// spool; this covers the rest: reasons, warnings, call IDs and what an
// agent reports about its session.
type scrubSink struct {
	sink engine.Sink
	sc   *scrub.Scrubber
}

func (k scrubSink) Observe(o engine.Observation) {
	if !k.sc.Empty() {
		str := func(x *string) { *x, _ = k.sc.String(*x) }
		str(&o.Reason)
		str(&o.CallID)
		str(&o.Tool)
		str(&o.Session)
		str(&o.Model)
		str(&o.Version)
		if len(o.Warnings) > 0 {
			w := make([]string, len(o.Warnings))
			for i, x := range o.Warnings {
				w[i], _ = k.sc.String(x)
			}
			o.Warnings = w
		}
	}
	k.sink.Observe(o)
}
