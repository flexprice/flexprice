package api

import "fmt"

// The layer's root package is in the layer too.
func Mount(name string) error {
	return fmt.Errorf("no route for %s", name) // want `CL011: .fmt.Errorf. returned across a layer`
}

func Describe(err error) string {
	return err.Error() // want `CL011: err.Error\(\) in the API layer`
}
