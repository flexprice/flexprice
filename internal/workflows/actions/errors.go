package actions

// StepError is a final step failure with a finished client message.
type StepError struct {
	Message string
}

func (e *StepError) Error() string {
	return e.Message
}
