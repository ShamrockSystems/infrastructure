package subscriptions

import (
	"errors"
	"fmt"

	"github.com/google/cel-go/cel"
	"github.com/google/cel-go/common/types"
	"github.com/google/cel-go/interpreter"

	"shamrock.systems/projects/internal/events"
)

// DefaultCostLimit caps one CEL evaluation. The cost metric counts the
// operations and their estimated expense while evaluating an expression; a
// normal filter costs tens of units. 10,000 keeps a runaway comprehension
// bounded while leaving plenty of room for real filters.
const DefaultCostLimit uint64 = 10_000

var (
	// ErrInvalidWhere marks a CEL expression that does not compile, is not a
	// bool, or has the wrong shape. It is returned to the caller at
	// subscription creation.
	ErrInvalidWhere = errors.New("invalid where expression")
	// ErrCostLimit marks an evaluation that exceeded its cost limit.
	ErrCostLimit = errors.New("cel cost limit exceeded")
)

// Program is a compiled CEL `where` expression over the `event` variable.
type Program struct {
	expr  string
	prg   cel.Program
	limit uint64
}

// CompileWhere compiles an expression with DefaultCostLimit.
func CompileWhere(where string) (*Program, error) {
	return CompileWhereWithLimit(where, DefaultCostLimit)
}

// CompileWhereWithLimit compiles an expression with an explicit per-evaluation
// cost limit. A non-positive limit uses DefaultCostLimit.
func CompileWhereWithLimit(where string, costLimit uint64) (*Program, error) {
	if costLimit == 0 {
		costLimit = DefaultCostLimit
	}
	env, err := cel.NewEnv(cel.Variable("event", cel.DynType))
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrInvalidWhere, err)
	}
	ast, iss := env.Compile(where)
	if iss.Err() != nil {
		return nil, fmt.Errorf("%w: %v", ErrInvalidWhere, iss.Err())
	}
	if out := ast.OutputType(); out != cel.BoolType && out != cel.DynType {
		return nil, fmt.Errorf("%w: expression has type %s, want bool", ErrInvalidWhere, out)
	}
	prg, err := env.Program(ast, cel.CostLimit(costLimit))
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrInvalidWhere, err)
	}
	return &Program{expr: where, prg: prg, limit: costLimit}, nil
}

// Eval evaluates the program against ev. Runtime type/no-such-key errors are
// returned as errors; callers (the matcher) treat them as a non-match so one
// malformed field cannot stall the event log.
func (p *Program) Eval(ev events.Event) (bool, error) {
	if p == nil {
		return true, nil
	}
	val, _, err := p.prg.Eval(EventVars(ev))
	if err != nil {
		var cancelled interpreter.EvalCancelledError
		if errors.As(err, &cancelled) && cancelled.Cause == interpreter.CostLimitExceeded {
			return false, fmt.Errorf("%w: %v", ErrCostLimit, err)
		}
		return false, fmt.Errorf("where expression %q: %w", p.expr, err)
	}
	if val == types.True {
		return true, nil
	}
	if val == types.False {
		return false, nil
	}
	if b, ok := val.Value().(bool); ok {
		return b, nil
	}
	return false, fmt.Errorf("where expression %q returned %s, want bool", p.expr, val.Type())
}

// Match evaluates only the structured prefilter.
func Match(sub Subscription, ev events.Event) bool {
	return sub.MatchesPrefilter(ev)
}
