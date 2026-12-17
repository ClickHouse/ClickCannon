package otelsim

import (
	"testing"
	"time"

	"clickcannon/internal/otelsim/sink"
	"clickcannon/internal/otelsim/spec"
)

// A run begins on the second it is told to, wherever that falls in the
// metric interval, and writes nothing from before it. So where one run ends
// and another begins (a container that was restarted, or a history run that
// ends where a live one began) no second is written twice and none is left
// out.
func TestRunsMeetWithoutOverlap(t *testing.T) {
	// Between two metric reports, and not on a whole minute.
	seam := testNow.Add(37 * time.Second)
	end := seam.Add(2 * time.Minute)
	window := func(end time.Time, backfill string) string {
		return writeSpec(t, func(sp *spec.Spec) {
			sp.Time.End = end.Format(time.RFC3339)
			sp.Time.Backfill = backfill
		})
	}
	sa, a := generate(t, Config{Threads: 2}, window(seam, "2m"), nil)
	sb, b := generate(t, Config{Threads: 2}, window(end, "2m"), nil)
	sc, c := generate(t, Config{Threads: 2}, window(end, "4m"), nil)

	if sa.End != seam.Unix() || sb.Start != seam.Unix() || sc.Start != sa.Start || sc.End != sb.End {
		t.Fatalf("the windows are %d..%d, %d..%d and %d..%d; the first two should meet at %d and the third span both",
			sa.Start, sa.End, sb.Start, sb.End, sc.Start, sc.End, seam.Unix())
	}
	at := func(ns int64) string { return time.Unix(0, ns).UTC().Format(time.RFC3339Nano) }
	for _, tab := range sink.Tables {
		x, y, whole := a.digests[tab], b.digests[tab], c.digests[tab]
		if x.rows == 0 || y.rows == 0 {
			t.Errorf("%s: %d and %d rows on the two sides", tab, x.rows, y.rows)
			continue
		}
		if y.first < seam.UnixNano() {
			t.Errorf("%s: the run that starts at %s has a row from %s", tab, at(seam.UnixNano()), at(y.first))
		}
		// A request under way when a window ends is reported when it is
		// over; nothing else of the first run is as late as the second.
		if tab != sink.Traces && tab != sink.Logs && x.last >= seam.UnixNano() {
			t.Errorf("%s: the run that ends at %s has a row from %s", tab, at(seam.UnixNano()), at(x.last))
		}
		// Requests arrive, and gauges and sums are reported, at times that
		// do not depend on where a run starts: the two runs have as many
		// spans and points as the one. (A histogram is first reported once
		// it has counted something, and log sources draw as they go, so
		// those two tables differ a little with where a run starts.)
		if tab == sink.Traces || tab == sink.Gauge || tab == sink.Sum {
			if x.rows+y.rows != whole.rows {
				t.Errorf("%s: the two runs write %d + %d = %d rows; one run over both windows writes %d",
					tab, x.rows, y.rows, x.rows+y.rows, whole.rows)
			}
		}
	}
}
