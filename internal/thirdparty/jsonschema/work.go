package jsonschema

import (
	"context"
	"errors"
)

// ErrWorkLimit indicates that compilation or validation reached its step,
// recursion, or numeric representation limit.
var ErrWorkLimit = errors.New("jsonschema: work limit exceeded")

// WorkLimits defines a positive step allowance and recursion ceiling for one
// compilation or validation. Steps count engine visits and the input sizes
// of operations that can grow with a schema or instance. MaxDepth limits
// nested engine calls, including reference expansion.
type WorkLimits struct {
	MaxSteps int // Total work across the operation, including all alternatives.
	MaxDepth int // Simultaneous recursive calls within the operation.
}

// workMeter belongs to a single synchronous operation. A nil meter selects
// the legacy engine path used by Compile and Validate.
type workMeter struct {
	ctx       context.Context // Checked at every work checkpoint.
	remaining int             // Steps available to the whole operation.
	depth     int             // Active recursive calls.
	maxDepth  int             // Maximum permitted active calls.
}

// newWorkMeter validates the limits and observes cancellation before the engine
// starts. Callers pass a non-nil context.
func newWorkMeter(ctx context.Context, limits WorkLimits) (*workMeter, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if limits.MaxSteps <= 0 || limits.MaxDepth <= 0 {
		return nil, errors.New("jsonschema: work limits must be positive")
	}
	return &workMeter{ctx: ctx, remaining: limits.MaxSteps, maxDepth: limits.MaxDepth}, nil
}

// charge reserves work before an operation. A zero charge checks cancellation
// alone. The private abort unwinds nested calls so combinators cannot turn an
// interrupted branch into an ordinary schema mismatch.
func (w *workMeter) charge(steps int) {
	if w == nil {
		return
	}
	if err := w.ctx.Err(); err != nil {
		panic(workAbort{cause: err})
	}
	if steps < 0 || steps > w.remaining {
		panic(workAbort{cause: ErrWorkLimit})
	}
	w.remaining -= steps
}

// chargeProduct reserves work for a repeated operation without overflowing
// when multiplying the item count by the work per item.
func (w *workMeter) chargeProduct(count, stepsPerItem int) {
	if w == nil {
		return
	}
	if count < 0 || stepsPerItem < 0 || (stepsPerItem > 0 && count > w.remaining/stepsPerItem) {
		w.charge(-1)
		return
	}
	w.charge(count * stepsPerItem)
}

// enter charges one visit and reserves a recursion level. Successful calls
// pair with leave when the recursive operation returns or unwinds.
func (w *workMeter) enter() {
	if w == nil {
		return
	}
	w.charge(1)
	if w.depth == w.maxDepth {
		panic(workAbort{cause: ErrWorkLimit})
	}
	w.depth++
}

// leave releases the recursion level held by the current call.
func (w *workMeter) leave() {
	if w != nil {
		w.depth--
	}
}

// workAbort carries a terminal cancellation or exhausted allowance to the
// bounded entry point without entering the schema error tree.
type workAbort struct{ cause error }

// recoverWork translates the engine's private abort at an opt-in API boundary.
// Unexpected panics retain the engine's existing behavior.
func recoverWork(err *error) {
	if recovered := recover(); recovered != nil {
		if abort, ok := recovered.(workAbort); ok {
			*err = abort.cause
			return
		}
		panic(recovered)
	}
}
