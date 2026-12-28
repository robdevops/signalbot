package feature

import (
	"context"
	"time"
)

// Failure is why something the bot sent, edited or deleted didn't go. A
// network says it of each error of its own (by what the error is, not by
// whether it answers later), and everything that tries again goes by it.
type Failure int

const (
	// Refused is the network's no, or its answer that couldn't be read:
	// asking again won't help, or may do it twice.
	Refused Failure = iota
	// Unsure is no answer, or the network failing itself, while it answers
	// other requests: it may or may not have gone, and is worth a few more
	// tries, but never many, as it may be one the network never takes.
	Unsure
	// Down is the network not reached, or saying to wait, or no room in the
	// bot: worth trying until that ends.
	Down
)

// upWithin is how long a network has to say it is up (Settled).
const upWithin = 10 * time.Second

// Settled is f once up, whether the network answers the bot now, is asked:
// Unsure where it doesn't is Down.
func (f Failure) Settled(up func(context.Context) bool) Failure {
	if f != Unsure {
		return f
	}
	ctx, cancel := context.WithTimeout(context.Background(), upWithin)
	defer cancel()
	if !up(ctx) {
		return Down
	}
	return Unsure
}

// Failed says why a post, or an edit, didn't go, if it asks (Why).
func (c *Clips) Failed(why Failure) {
	if c != nil && c.Why != nil {
		*c.Why = why
	}
}

// Asking is clips that only say why, where c do.
func (c *Clips) Asking() *Clips {
	if c == nil {
		return nil
	}
	return &Clips{Why: c.Why}
}

// Later reports whether part of a post failed, as why (Settled by up) says,
// so that the whole post is one to send again, whatever went before the
// part, and then says so (Why): the network is down, or it isn't but
// didn't take the text. An upload it didn't take may be one it never does,
// so the post goes on without that. It is false for a post that doesn't
// ask, which goes on with what it can.
func (c *Clips) Later(why Failure, upload bool, up func(context.Context) bool) bool {
	if c == nil || c.Why == nil {
		return false
	}
	if why = why.Settled(up); why == Refused || why == Unsure && upload {
		return false
	}
	c.Failed(why)
	return true
}
