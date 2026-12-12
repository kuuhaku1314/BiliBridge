package danmaku

import (
	"time"

	"bilibridge/internal/potplayer"
)

type playbackClock struct {
	started      time.Time
	lastSample   sample
	rateAnchor   sample
	lastProgress time.Time
	origin       time.Duration
	floor        time.Duration
	speed        float64
}

// motionClock advances only with elapsed time while the player is running.
// Video timestamps schedule new comments without repositioning active ones.
type motionClock struct {
	elapsed time.Duration
	since   time.Time
}

func (c *motionClock) position(now time.Time) time.Duration {
	if c.since.IsZero() {
		return c.elapsed
	}
	return c.elapsed + max(0, now.Sub(c.since))
}

func (c *motionClock) setPlaying(playing bool, now time.Time) {
	if playing && c.since.IsZero() {
		c.since = now
	} else if !playing && !c.since.IsZero() {
		c.elapsed = c.position(now)
		c.since = time.Time{}
	}
}

func (c *playbackClock) position(now time.Time) time.Duration {
	return max(c.floor, c.estimate(now))
}

func (c *playbackClock) estimate(now time.Time) time.Duration {
	if c.lastSample.status != potplayer.Playing {
		return max(0, c.origin)
	}
	// Extrapolate briefly during a delayed poll, then wait for player progress.
	end := c.lastSample.when.Add(1500 * time.Millisecond)
	if now.After(end) {
		now = end
	}
	elapsed := max(0, now.Sub(c.started))
	return max(0, c.origin+time.Duration(c.speed*float64(elapsed)))
}

// observe tracks media time for scheduling new comments. Active comments use motionClock.
func (c *playbackClock) observe(s sample) bool {
	previous := c.lastSample
	estimate := c.estimate(s.when)
	visible := max(c.floor, estimate)
	delta := s.at - visible
	step := s.at - previous.at
	advanced := step != 0
	interval := s.when.Sub(c.lastProgress)
	const seekTolerance = 650 * time.Millisecond
	const phaseTolerance = 200 * time.Millisecond
	// Sparse position reports can span several seconds of media at 2x or 4x
	// before we have learned the rate. Keep the usual seek tolerance for short polls.
	forwardLimit := max(float64(interval)*max(1, c.speed)+float64(seekTolerance),
		4*float64(interval)+float64(phaseTolerance))
	pausedSeek := previous.status == potplayer.Paused && (s.at-c.rateAnchor.at).Abs() > 250*time.Millisecond
	reset := previous.when.IsZero() || pausedSeek || step < -250*time.Millisecond ||
		float64(step) > forwardLimit
	c.lastSample = s
	c.started = s.when
	if reset || advanced || s.status != previous.status {
		c.lastProgress = s.when
	}
	switch {
	case reset, s.status != previous.status:
		c.origin, c.floor, c.speed = s.at, 0, 1
		c.rateAnchor = s
	case s.status != potplayer.Playing:
		c.origin, c.floor, c.speed = s.at, 0, 0
	default:
		c.origin, c.floor = estimate, visible
		if advanced {
			// PotPlayer can repeat a timestamp, then report several advances in a
			// burst. Estimate the rate over a full second to smooth quantization.
			drift := delta - max(-phaseTolerance, min(phaseTolerance, delta))
			if c.speed == 0 {
				c.speed = 1
			}
			// After slowing down the estimate may be ahead of the player.
			// Re-anchor it and let the scheduling cursor wait for it to catch up.
			c.origin = max(s.at-phaseTolerance, min(estimate, s.at+phaseTolerance))
			if window := s.when.Sub(c.rateAnchor.when); window >= time.Second {
				if drift != 0 {
					rate := float64(s.at-c.rateAnchor.at) / float64(window)
					c.speed = max(0, rate+max(-0.08, min(0.08, float64(drift)/float64(3*time.Second))))
				}
				c.rateAnchor = s
			}
		} else if s.when.Sub(c.lastProgress) > 1200*time.Millisecond {
			c.speed = 0
		}
	}
	return reset
}
