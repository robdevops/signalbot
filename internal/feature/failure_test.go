package feature

import (
	"context"
	"testing"
)

// Only a failure nothing answered asks whether the network is up. A post
// waits for the network, or for a text it didn't answer, never for an
// upload it didn't take while it answers, nor where it was refused or
// doesn't ask.
func TestLater(t *testing.T) {
	for _, tc := range []struct {
		why          Failure
		up, upload   bool
		later, asked bool
		says         Failure
	}{
		{Refused, false, false, false, false, Refused},
		{Unsure, true, false, true, true, Unsure},
		{Unsure, true, true, false, true, Refused},
		{Unsure, false, true, true, true, Down},
		{Down, true, true, true, false, Down},
	} {
		var why Failure
		asked := false
		up := func(context.Context) bool { asked = true; return tc.up }
		if later := (&Clips{Why: &why}).Later(tc.why, tc.upload, up); later != tc.later || asked != tc.asked || why != tc.says {
			t.Errorf("%+v: later %v, asked %v, says %v", tc, later, asked, why)
		}
		var none *Clips
		none.Failed(Down)
		if none.Later(tc.why, tc.upload, up) || (&Clips{}).Later(tc.why, tc.upload, up) {
			t.Errorf("%+v: a post that doesn't ask waits", tc)
		}
	}
}
