package v1

import "fmt"

type stringer interface{ Error() string }

func (h *Handler) Respond(err error, s stringer) map[string]string {
	if err == nil {
		return nil
	}
	return map[string]string{
		"error": err.Error(), // want `CL011: err.Error\(\) in the API layer puts internal error text in a response; return the ierr error and let the error handler render its hint`
		"other": s.Error(),
	}
}

func (h *Handler) Fail() error {
	return fmt.Errorf("boom") // want `CL011: .fmt.Errorf. returned across a layer`
}
