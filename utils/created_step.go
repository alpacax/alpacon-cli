package utils

import "slices"

// CreatedStep names what a failed operation already created on the server, such as an
// upload; it says nothing of how far that got, so check it before running the operation again.
type CreatedStep struct {
	Step string `json:"step"`
	ID   string `json:"id"`
}

type createdStepsError struct {
	error
	steps []CreatedStep
}

// WithCreatedSteps returns err carrying steps for the error envelope's context.created,
// or err itself when it is nil or steps is empty.
func WithCreatedSteps(err error, steps ...CreatedStep) error {
	if err == nil || len(steps) == 0 {
		return err
	}
	return &createdStepsError{error: err, steps: steps}
}

func (e *createdStepsError) Unwrap() error { return e.error }

// CreatedSteps returns every distinct step err's chain records, in chain order.
func CreatedSteps(err error) []CreatedStep {
	var steps []CreatedStep
	for e := range errorChain(err) {
		if carrier, ok := e.(*createdStepsError); ok {
			for _, step := range carrier.steps {
				if !slices.Contains(steps, step) { // a step recorded again further down the chain
					steps = append(steps, step)
				}
			}
		}
	}
	return steps
}
