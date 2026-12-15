package service

import (
	"errors"
	"fmt"
)

var errBase = errors.New("a sentinel declaration is fine")

func (s *Service) FailPlain(id string) error {
	if id == "" {
		return errors.New("id required") // want `CL011: .errors.New. returned across a layer; build it with ierr.WithError\(err\).WithHint\(...\).Mark\(ierr.Err…\) so the caller can map it`
	}
	return fmt.Errorf("lookup %s: %w", id, errBase) // want `CL011: .fmt.Errorf. returned across a layer`
}

func (s *Service) FailAcrossLines(id string) (string, error) {
	return "", fmt.Errorf( // want `CL011: .fmt.Errorf. returned across a layer; build it with ierr.WithError\(err\).WithHint\(...\).Mark\(ierr.Err…\) so the caller can map it \(lines \d+-\d+\)`
		"lookup %s", id)
}

func (s *Service) FailWrapped(id string) error {
	return wrap(fmt.Errorf("inner %s", id))
}

func (s *Service) FailInLiteral(id string) error {
	build := func() error {
		return fmt.Errorf("inside a literal of an exported method %s", id) // want `CL011: .fmt.Errorf. returned across a layer`
	}
	return build()
}

func (s *Service) helperMayBePlain(id string) error {
	return fmt.Errorf("an unexported helper's caller wraps this %s", id)
}

func (s *Service) FailSentinel() error {
	return errBase
}

func wrap(err error) error { return err }
