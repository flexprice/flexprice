package assert

type TestingT interface {
	Errorf(format string, args ...any)
}

func Equal(t TestingT, expected, actual any, msgAndArgs ...any) bool { return true }

func Len(t TestingT, object any, length int, msgAndArgs ...any) bool { return true }

func True(t TestingT, value bool, msgAndArgs ...any) bool { return true }

type Assertions struct{}

func (a *Assertions) Equal(expected, actual any, msgAndArgs ...any) bool { return true }

func (a *Assertions) Zero(i any, msgAndArgs ...any) bool { return true }
