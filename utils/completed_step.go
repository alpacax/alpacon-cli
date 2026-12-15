package utils

import "slices"

// CompletedStep names what a failed operation already created on the server, such as an
// upload; it says nothing of how far that got, so check it before running the operation again.
type CompletedStep struct {
	Step string `json:"step"`
	ID   string `json:"id"`
}

type completedStepsError struct {
	error
	steps []CompletedStep
}

// WithCompletedSteps returns err carrying steps for the error envelope's context.completed,
// or err itself when it is nil or steps is empty.
func WithCompletedSteps(err error, steps ...CompletedStep) error {
	if err == nil || len(steps) == 0 {
		return err
	}
	return &completedStepsError{error: err, steps: steps}
}

func (e *completedStepsError) Unwrap() error { return e.error }

// CompletedSteps returns every distinct step err's chain records as taken effect, in chain order.
func CompletedSteps(err error) []CompletedStep {
	var steps []CompletedStep
	for e := range errorChain(err) {
		if carrier, ok := e.(*completedStepsError); ok {
			for _, step := range carrier.steps {
				if !slices.Contains(steps, step) { // a step recorded again further down the chain
					steps = append(steps, step)
				}
			}
		}
	}
	return steps
}
