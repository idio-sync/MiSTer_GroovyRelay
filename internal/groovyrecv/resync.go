package groovyrecv

import "time"

// resyncInterval spaces deliberate echo gaps. The relay acts on at most one
// gap per 30 fields (~0.5 s, deltaResyncMinTicks in internal/dataplane), so
// anything closer together only costs it timing feedback.
const resyncInterval = 550 * time.Millisecond

// resync asks the sender for full fields after a loss. The protocol has no
// message for that, but the relay reads a skipped frame echo as a lost BLIT
// and answers with a full field of each polarity (noteEchoAdvance). So leaving
// out exactly one ACK is the request.
//
// The relay may miss the request, because it is inside its rate limit or
// because a full field is lost as well, so it is repeated once if a polarity
// is still waiting after resyncInterval. After that its periodic full field
// takes over.
type resync struct {
	waiting [2]bool // polarity cannot be shown until a full field arrives

	pending bool      // leave out the next ACK
	skipped bool      // the last ACK was left out
	lastGap time.Time // last echo gap the sender was given
	retryAt time.Time
	retries int
}

// lost notes that a field of this polarity will not be shown.
func (r *resync) lost(field uint8, now time.Time) {
	r.waiting[field&1] = true
	if r.lastGap.IsZero() || now.Sub(r.lastGap) >= resyncInterval {
		r.pending = true
		return
	}
	// Too soon after the last gap to be acted on.
	r.retries, r.retryAt = 1, r.lastGap.Add(resyncInterval)
}

// gapSeen notes that the echo is about to skip by itself, because a whole
// header went missing or the sender skipped frame numbers. polarities is how
// many the sender's fields have: waiting for one that never comes would end in
// another request, and the relay ignores a request that follows too soon.
func (r *resync) gapSeen(now time.Time, polarities int) {
	r.waiting = [2]bool{polarities > 0, polarities > 1}
	r.gap(now)
	r.retries = 1
}

func (r *resync) gap(now time.Time) {
	r.pending = false
	r.lastGap, r.retryAt = now, now.Add(resyncInterval)
}

// full notes that a polarity is showing complete fields again.
func (r *resync) full(field uint8) { r.waiting[field&1] = false }

// withhold is asked once per field header and reports whether to leave out its
// ACK. It never says so twice in a row: the sender needs ACKs to stay in step,
// and one missing echo is all the signal there is.
func (r *resync) withhold(now time.Time) bool {
	if r.skipped {
		r.skipped = false
		return false
	}
	switch {
	case r.pending:
		r.gap(now)
		r.retries = 1
	case r.retries > 0 && (r.waiting[0] || r.waiting[1]) && !now.Before(r.retryAt):
		r.gap(now)
		r.retries--
	default:
		return false
	}
	r.skipped = true
	return true
}
