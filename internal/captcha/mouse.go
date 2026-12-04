package captcha

import (
	"context"
	"crypto/rand"
	"encoding/binary"
	"fmt"
	"math"
	"sync/atomic"
	"time"

	"github.com/xtrcom/xt-nichrome/internal/types"
)

// Pointer motion constants. Inter-event gaps stay inside the 30-120ms band a
// human hand produces; anything faster reads as automation to the widget's
// behavioural collector.
const (
	gapMinMS = 30
	gapMaxMS = 120
	// microStepPX is the typical micro-jitter amplitude applied to intermediate
	// points so no two runs produce identical trajectories.
	microStepPX = 0.75
	// overshootFrac is how far past the target the pointer travels before it
	// settles back, as a fraction of the total distance.
	overshootMax = 0.06
)

// randFloat64 returns a value in [0,1). crypto/rand keeps trajectories
// unpredictable across processes; a failure degrades to the midpoint rather than
// panicking inside a solver.
func randFloat64() float64 {
	var b [8]byte
	if _, err := rand.Read(b[:]); err != nil {
		return 0.5
	}
	return float64(binary.LittleEndian.Uint64(b[:])>>11) / (1 << 53)
}

func randRange(lo, hi float64) float64 {
	if hi <= lo {
		return lo
	}
	return lo + randFloat64()*(hi-lo)
}

// randTriangular returns a value in [-halfSpan,+halfSpan) peaked at zero, so
// jitter clusters near the intended point without ever sitting exactly on it.
func randTriangular(halfSpan float64) float64 {
	return ((randFloat64() + randFloat64()) - 1.0) * halfSpan
}

func randIntRange(lo, hi int) int {
	if hi <= lo {
		return lo
	}
	return lo + int(randFloat64()*float64(hi-lo+1))
}

// paceDivisor compresses humanized inter-event delays. It is 1 in production and
// the test suite raises it so a humanized run exercises the same code path without
// spending real seconds. Atomic so a future t.Parallel() cannot race it, and never
// read from the environment: timings a real page sees are always the constants.
var paceDivisor atomic.Int64

func init() { paceDivisor.Store(1) }

// sleepCtx waits for d, shortened by paceDivisor. Cancellation wins over the wait.
func sleepCtx(ctx context.Context, d time.Duration) error {
	if d <= 0 {
		return ctx.Err()
	}
	if div := paceDivisor.Load(); div > 1 {
		d = time.Duration(int64(d) / div)
		if d <= 0 {
			d = time.Microsecond
		}
	}
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}

// pointer owns the synthetic (or caller-supplied) cursor for one Solve run.
type pointer struct {
	page   CDPPage
	driver MouseDriver
	human  bool
	x, y   float64
	seeded bool
	logf   func(string, ...any)
	moved  int
}

// ensureSeed places the virtual cursor at a plausible desktop entry coordinate
// so the first move is a real trajectory rather than a teleport from (0,0).
func (p *pointer) ensureSeed(ctx context.Context) error {
	if p.seeded {
		return nil
	}
	p.x = math.Round(randRange(180, 900))
	p.y = math.Round(randRange(120, 520))
	p.seeded = true
	return nil
}

// dispatchMouse sends one Input.dispatchMouseEvent.
func (p *pointer) dispatchMouse(ctx context.Context, evType string, x, y float64, button string, buttons, clickCount int) error {
	params := map[string]any{
		"type":        evType,
		"x":           x,
		"y":           y,
		"button":      button,
		"buttons":     buttons,
		"clickCount":  clickCount,
		"pointerType": "mouse",
	}
	if err := p.page.Call(ctx, "Input.dispatchMouseEvent", params, nil); err != nil {
		return err
	}
	return nil
}

// moveTo walks the pointer to (tx,ty) with a cubic Bézier arc under a
// Flash–Hogan minimum-jerk profile, optional micro-jitter, and 30-120ms gaps.
// It returns the intermediate points it visited (excluding the entry point and
// including the target) so tests can prove humanization happened.
func (p *pointer) moveTo(ctx context.Context, tx, ty float64) ([]Point, error) {
	if err := p.ensureSeed(ctx); err != nil {
		return nil, err
	}
	startX, startY := p.x, p.y
	dx := tx - startX
	dy := ty - startY
	dist := math.Hypot(dx, dy)

	steps := 6
	switch {
	case dist < 6:
		steps = 5
	case dist < 40:
		steps = 5
	case dist < 220:
		steps = 6
	case dist < 600:
		steps = 8
	default:
		steps = 10
	}
	if !p.human {
		steps = 1
	}

	var nx, ny float64
	if dist > 1e-6 {
		nx = -dy / dist
		ny = dx / dist
	}
	arc1 := dist * randRange(-0.16, 0.16)
	arc2 := dist * randRange(-0.09, 0.09)
	c1x := startX + dx*randRange(0.22, 0.36) + nx*arc1
	c1y := startY + dy*randRange(0.22, 0.36) + ny*arc1
	c2x := startX + dx*randRange(0.64, 0.80) + nx*arc2
	c2y := startY + dy*randRange(0.64, 0.80) + ny*arc2

	// Overshoot target for the final approach: humans land slightly past and
	// correct. The overshoot point is a real dispatch, then a short correction.
	over := dist * randRange(0, overshootMax)

	var visited []Point
	for i := 1; i <= steps; i++ {
		u := float64(i) / float64(steps)
		u2 := u * u
		u3 := u2 * u
		s := 10*u3 - 15*u2*u2 + 6*u3*u2 // minimum-jerk
		inv := 1 - s
		wx := inv*inv*inv*startX + 3*inv*inv*s*c1x + 3*inv*s*s*c2x + s*s*s*tx
		wy := inv*inv*inv*startY + 3*inv*inv*s*c1y + 3*inv*s*s*c2y + s*s*s*ty
		if i < steps {
			wx += randTriangular(microStepPX)
			wy += randTriangular(microStepPX)
		} else {
			if p.human && over > 0.5 && dist > 8 {
				wx += (dx / dist) * over
				wy += (dy / dist) * over
			}
			wx = math.Round(wx*100) / 100
			wy = math.Round(wy*100) / 100
		}
		if err := p.emitMove(ctx, wx, wy, dist, i, steps); err != nil {
			return visited, err
		}
		visited = append(visited, Point{X: wx, Y: wy})
		if err := sleepCtx(ctx, gapDuration(i, steps, p.human)); err != nil {
			return visited, err
		}
	}
	// Correct back onto the exact target after an overshoot.
	if p.human && over > 0.5 && dist > 8 {
		if err := p.emitMove(ctx, tx, ty, dist, steps, steps); err != nil {
			return visited, err
		}
		visited = append(visited, Point{X: tx, Y: ty})
		if err := sleepCtx(ctx, gapDuration(1, 1, true)); err != nil {
			return visited, err
		}
	}
	p.x, p.y = tx, ty
	return visited, nil
}

func (p *pointer) emitMove(ctx context.Context, x, y, dist float64, i, steps int) error {
	if p.driver != nil {
		if err := p.driver.MoveTo(ctx, int(math.Round(x)), int(math.Round(y))); err != nil {
			return err
		}
		p.moved++
		return nil
	}
	if err := p.dispatchMouse(ctx, "mouseMoved", x, y, "none", 0, 0); err != nil {
		return err
	}
	p.moved++
	return nil
}

// gapDuration yields a 30-120ms pause, compressed for very long paths so a
// 10-step approach cannot blow a 90s budget, and lengthened at the landing point
// where a human slows down.
func gapDuration(i, steps int, human bool) time.Duration {
	if !human {
		return 0
	}
	lo := float64(gapMinMS)
	hi := float64(gapMaxMS)
	if steps > 8 {
		lo *= 0.5
		hi *= 0.6
	}
	if i == steps {
		hi *= 1.25
	}
	ms := randRange(lo, hi)
	if ms < 1 {
		ms = 1
	}
	return time.Duration(ms) * time.Millisecond
}

// down presses the primary button at the current pointer position.
func (p *pointer) down(ctx context.Context) error {
	if p.driver != nil {
		return p.driver.Down(ctx)
	}
	return p.dispatchMouse(ctx, "mousePressed", p.x, p.y, "left", 1, 1)
}

// up releases the primary button at the current pointer position.
func (p *pointer) up(ctx context.Context) error {
	if p.driver != nil {
		return p.driver.Up(ctx)
	}
	return p.dispatchMouse(ctx, "mouseReleased", p.x, p.y, "left", 0, 1)
}

// click presses and releases with a realistic hold duration.
func (p *pointer) click(ctx context.Context) error {
	if err := p.down(ctx); err != nil {
		return err
	}
	hold := time.Duration(randIntRange(45, 140)) * time.Millisecond
	if !p.human {
		hold = 2 * time.Millisecond
	}
	if err := sleepCtx(ctx, hold); err != nil {
		return err
	}
	return p.up(ctx)
}

// pickTarget chooses a press point inside rect. Off-centre targeting is the
// point: a widget that sees every click at exactly the geometric centre of its
// own box knows it is being driven. The chosen point is biased by a triangular
// distribution and clamped to the inner 30-70% band the spec requires.
func pickTarget(r Rect, human bool) Point {
	cx := float64(r.X) + float64(r.W)/2
	cy := float64(r.Y) + float64(r.H)/2
	if !human || r.Empty() {
		return Point{X: cx, Y: cy}
	}
	// Fractions in [0.35,0.65] measured from the box origin.
	fx := 0.35 + randFloat64()*0.30
	fy := 0.35 + randFloat64()*0.30
	return Point{
		X: float64(r.X) + float64(r.W)*fx,
		Y: float64(r.Y) + float64(r.H)*fy,
	}
}

// dragPath drives a press → N moves → release sequence across a puzzle canvas.
// Supplied points are absolute viewport coordinates; an auto path is synthesised
// from start to delta using an ease-in-out curve with 2-6px jitter.
func (p *pointer) dragPath(ctx context.Context, start Point, path []Point, human bool) error {
	if err := p.ensureSeed(ctx); err != nil {
		return err
	}
	// Approach the handle first, like a hand reaching for it.
	if _, err := p.moveTo(ctx, start.X, start.Y); err != nil {
		return err
	}
	if err := p.down(ctx); err != nil {
		return err
	}
	// A short settle before the drag begins is what a human does after grabbing.
	if err := sleepCtx(ctx, time.Duration(randIntRange(60, 180))*time.Millisecond); err != nil {
		_ = p.up(ctx)
		return err
	}
	for _, pt := range path {
		x, y := pt.X, pt.Y
		if human {
			x += randTriangular(3)
			y += randTriangular(3)
		}
		if err := p.dispatchMouse(ctx, "mouseMoved", x, y, "left", 1, 0); err != nil {
			_ = p.up(ctx)
			return err
		}
		p.x, p.y = x, y
		p.moved++
		if err := sleepCtx(ctx, time.Duration(randIntRange(14, 46))*time.Millisecond); err != nil {
			_ = p.up(ctx)
			return err
		}
	}
	if err := sleepCtx(ctx, time.Duration(randIntRange(40, 120))*time.Millisecond); err != nil {
		_ = p.up(ctx)
		return err
	}
	return p.up(ctx)
}

// easeInOutPath synthesises a drag path of n points from start to start+delta
// with a cubic ease-in-out velocity profile.
func easeInOutPath(start Point, delta Point, n int, human bool) []Point {
	if n < 4 {
		n = 4
	}
	if n > 48 {
		n = 48
	}
	out := make([]Point, 0, n)
	for i := 1; i <= n; i++ {
		u := float64(i) / float64(n)
		// Cubic ease-in-out.
		var s float64
		if u < 0.5 {
			s = 4 * u * u * u
		} else {
			s = 1 - math.Pow(-2*u+2, 3)/2
		}
		x := start.X + delta.X*s
		y := start.Y + delta.Y*s
		if human && i < n {
			x += randTriangular(2.5)
			y += randTriangular(2.5)
		}
		out = append(out, Point{X: x, Y: y})
		if human && i < n {
			// Nothing else: pacing is applied by dragPath.
		}
	}
	return out
}

func browserErr(err error) error {
	if err == nil {
		return nil
	}
	var ae *types.APIError
	if ok := asAPIError(err, &ae); ok {
		return ae
	}
	return err
}

func asAPIError(err error, target **types.APIError) bool {
	if err == nil {
		return false
	}
	if ae, ok := err.(*types.APIError); ok {
		*target = ae
		return true
	}
	return false
}

var _ = fmt.Sprintf
