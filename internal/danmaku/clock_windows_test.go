package danmaku

import (
	"testing"
	"time"

	"bilibridge/internal/potplayer"
)

func TestPlaybackClockAdvancesBetweenSamples(t *testing.T) {
	start := time.Unix(0, 0)
	var clock playbackClock
	clock.observe(sample{10 * time.Second, start, potplayer.Playing})
	for elapsed := 20 * time.Millisecond; elapsed <= 400*time.Millisecond; elapsed += 20 * time.Millisecond {
		if got, want := clock.position(start.Add(elapsed)), 10*time.Second+elapsed; got != want {
			t.Fatalf("position after %v = %v, want %v", elapsed, got, want)
		}
	}
	next := start.Add(400 * time.Millisecond)
	before := clock.position(next)
	if clock.observe(sample{10250 * time.Millisecond, next, potplayer.Playing}) {
		t.Fatal("a slightly delayed sample was treated as a seek")
	}
	if after := clock.position(next); after != before {
		t.Fatalf("timing correction stepped from %v to %v", before, after)
	}
	if after := clock.position(next.Add(time.Second / 60)); after <= before {
		t.Fatalf("clock stopped after correction at %v", after)
	}
}

func TestPlaybackClockKeepsSpeedAcrossRepeatedPositions(t *testing.T) {
	start := time.Unix(0, 0)
	var clock playbackClock
	clock.observe(sample{10 * time.Second, start, potplayer.Playing})
	for elapsed := 90 * time.Millisecond; elapsed < 500*time.Millisecond; elapsed += 90 * time.Millisecond {
		clock.observe(sample{10 * time.Second, start.Add(elapsed), potplayer.Playing})
	}
	if got := clock.position(start.Add(500 * time.Millisecond)); got != 10500*time.Millisecond {
		t.Fatalf("duplicate position samples changed playback speed, got %v", got)
	}
}

func TestPlaybackClockDoesNotJumpBackWhenVideoResumes(t *testing.T) {
	start := time.Unix(0, 0)
	var clock playbackClock
	clock.observe(sample{10 * time.Second, start, potplayer.Playing})
	when := start.Add(1300 * time.Millisecond)
	before := clock.position(when)
	if clock.observe(sample{10500 * time.Millisecond, when, potplayer.Playing}) {
		t.Fatal("forward progress after a slow frame was misidentified as a seek")
	}
	if after := clock.position(when); after != before {
		t.Fatalf("overlay moved backwards from %v to %v", before, after)
	}
	when = when.Add(140 * time.Millisecond)
	if !clock.observe(sample{9 * time.Second, when, potplayer.Playing}) || clock.position(when) != 9*time.Second {
		t.Fatal("explicit backwards seek did not reset the overlay")
	}
}

func TestPlaybackClockIgnoresJitterOnNewTimestamps(t *testing.T) {
	start := time.Unix(0, 0)
	var clock playbackClock
	clock.observe(sample{time.Second, start, potplayer.Playing})
	for i, elapsed := range []time.Duration{580, 1030, 1600, 2040} {
		at := time.Second + time.Duration(i+1)*500*time.Millisecond
		when := start.Add(elapsed * time.Millisecond)
		if clock.observe(sample{at, when, potplayer.Playing}) || clock.speed != 1 {
			t.Fatalf("sample %d changed the speed to %f", i, clock.speed)
		}
	}
}

func TestPlaybackClockPausesAndResetsAfterSeek(t *testing.T) {
	start := time.Unix(0, 0)
	var clock playbackClock
	clock.observe(sample{time.Second, start, potplayer.Playing})
	clock.observe(sample{1500 * time.Millisecond, start.Add(500 * time.Millisecond), potplayer.Paused})
	if got := clock.position(start.Add(2 * time.Second)); got != 1500*time.Millisecond {
		t.Fatalf("position advanced while paused to %v", got)
	}
	seek := start.Add(3 * time.Second)
	if !clock.observe(sample{time.Minute, seek, potplayer.Paused}) || clock.position(seek) != time.Minute {
		t.Fatal("clock did not move to the seek target while paused")
	}
	clock.observe(sample{time.Minute, seek.Add(time.Second), potplayer.Playing})
	if got := clock.position(seek.Add(2 * time.Second)); got != time.Minute+time.Second {
		t.Fatalf("clock did not resume from the seek target, got %v", got)
	}
}

func TestCommentMotionUsesElapsedTime(t *testing.T) {
	start := time.Unix(1, 0)
	var motion motionClock
	motion.setPlaying(true, start)
	motion.setPlaying(true, start.Add(500*time.Millisecond))
	motion.setPlaying(false, start.Add(time.Second))
	if got := motion.position(start.Add(5 * time.Second)); got != time.Second {
		t.Fatalf("paused motion was %v, want 1s", got)
	}
	motion.setPlaying(true, start.Add(5*time.Second))
	if got := motion.position(start.Add(6 * time.Second)); got != 2*time.Second {
		t.Fatalf("resumed motion was %v, want 2s", got)
	}
}

func TestPlaybackClockSchedulesCommentsAtPlayerSpeed(t *testing.T) {
	start := time.Unix(0, 0)
	var clock playbackClock
	clock.observe(sample{0, start, potplayer.Playing})
	var media, elapsed time.Duration
	const interval = 100 * time.Millisecond
	for _, rate := range []float64{2, 0.5, 1} {
		for range 600 {
			elapsed += interval
			media += time.Duration(rate * float64(interval))
			if clock.observe(sample{media, start.Add(elapsed), potplayer.Playing}) {
				t.Fatal("continuous playback was classified as a seek")
			}
		}
		drift := clock.position(start.Add(elapsed)) - media
		if drift < -500*time.Millisecond || drift > 500*time.Millisecond {
			t.Fatalf("at %gx playback comments are %v away from the media position", rate, drift)
		}
	}
}

func TestPlaybackClockQuantizedSamplesAndBursts(t *testing.T) {
	start := time.Unix(0, 0)
	var clock playbackClock
	clock.observe(sample{0, start, potplayer.Playing})
	for second := 1; second <= 15; second++ {
		base := time.Duration(second-1) * time.Second
		for tick := 1; tick <= 9; tick++ {
			clock.observe(sample{base, start.Add(base + time.Duration(tick)*100*time.Millisecond), potplayer.Playing})
		}
		when := start.Add(base + time.Second)
		clock.observe(sample{base + 500*time.Millisecond, when, potplayer.Playing})
		clock.observe(sample{base + time.Second, when.Add(time.Millisecond), potplayer.Playing})
		if clock.speed > 2 || (clock.position(when.Add(100*time.Millisecond))-time.Duration(second)*time.Second).Abs() > 600*time.Millisecond {
			t.Fatalf("bursty 1x reporting produced runaway interpolation at second %d: %+v", second, clock)
		}
	}
}

func TestPlaybackClockTracksSparseSpeedChanges(t *testing.T) {
	start := time.Unix(0, 0)
	for _, report := range []struct {
		interval  time.Duration
		duplicate bool
	}{{700 * time.Millisecond, false}, {900 * time.Millisecond, false}, {900 * time.Millisecond, true}} {
		interval := report.interval
		var clock playbackClock
		var media, wall time.Duration
		clock.observe(sample{0, start, potplayer.Playing})
		for _, speed := range []float64{2, 4, 1} {
			for range 30 {
				if report.duplicate {
					clock.observe(sample{media, start.Add(wall + interval/2), potplayer.Playing})
				}
				wall += interval
				media += time.Duration(speed * float64(interval))
				if clock.observe(sample{media, start.Add(wall), potplayer.Playing}) {
					t.Fatalf("steady %gx playback at %v poll interval cleared visible comments", speed, interval)
				}
			}
			if delta := clock.position(start.Add(wall)) - media; delta.Abs() > 500*time.Millisecond {
				t.Fatalf("%gx playback with %v samples drifted by %v", speed, interval, delta)
			}
		}
		if !clock.observe(sample{media + time.Minute, start.Add(wall + interval), potplayer.Playing}) {
			t.Fatal("a jump to the next minute was missed")
		}
	}
}

func TestFocusLossPreservesPausedFrame(t *testing.T) {
	// Keep one extra reference so this test does not require a GDI window.
	g := &glyph{refs: 2}
	items := []sprite{{glyph: g, start: time.Second, expiry: 15 * time.Second}}
	last := 12 * time.Second
	var surface canvas
	remaining, cursor := surface.hidden(items, last, last, true, potplayer.Paused)
	if len(remaining) != 1 || remaining[0] != items[0] || cursor != last || g.refs != 2 {
		t.Fatal("switching away from a paused player changed its frozen frame")
	}
	remaining, cursor = surface.hidden(remaining, cursor, last+time.Second, true, potplayer.Playing)
	if len(remaining) != 1 || cursor != last+750*time.Millisecond {
		t.Fatal("background playback should skip old arrivals and preserve active comments")
	}
	remaining, _ = surface.hidden(remaining, cursor, last+time.Second, false, potplayer.Paused)
	if len(remaining) != 0 || g.refs != 1 {
		t.Fatal("disabling comments did not release the visible frame")
	}
}

func TestPlaybackClockSeeksAfterLongPause(t *testing.T) {
	start := time.Unix(0, 0)
	for _, status := range []potplayer.Status{potplayer.Paused, potplayer.Playing} {
		var clock playbackClock
		clock.observe(sample{time.Minute, start, potplayer.Paused})
		clock.observe(sample{time.Minute, start.Add(time.Minute), potplayer.Paused})
		if clock.observe(sample{time.Minute + time.Millisecond, start.Add(time.Minute + 500*time.Millisecond), potplayer.Paused}) {
			t.Fatal("timestamp jitter while paused was classified as a seek")
		}
		if !clock.observe(sample{70 * time.Second, start.Add(time.Minute + time.Second), status}) {
			t.Fatalf("the overlay must clear pre-seek comments even after a long pause (status %v)", status)
		}
	}
}

func TestLayoutScalesFontAndUsesRequestedArea(t *testing.T) {
	const height, line = 2160, 50
	if normal, small := (Layout{}).fontPixels(height, 144), (Layout{FontScale: 0.75}).fontPixels(height, 144); normal != 36 || small != 27 {
		t.Fatalf("4K font sizes were %d and %d", normal, small)
	}
	if full, half := (Layout{}).rollingRows(height, line), (Layout{Area: 50}).rollingRows(height, line); full != 41 || half != 21 {
		t.Fatalf("4K row counts were %d and %d", full, half)
	}
}
