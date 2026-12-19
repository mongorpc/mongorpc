package oauth

import "time"

// SetClock replaces the verifier's clock.
func SetClock(v *Verifier, now func() time.Time) { v.now = now }
