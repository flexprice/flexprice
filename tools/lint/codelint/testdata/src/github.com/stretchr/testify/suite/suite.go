package suite

import "testing"

type Suite struct {
	t *testing.T
}

func (s *Suite) T() *testing.T { return s.t }

func (s *Suite) Run(name string, subtest func()) bool { return true }
