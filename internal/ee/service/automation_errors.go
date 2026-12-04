package service

import ierr "github.com/flexprice/flexprice/internal/errors"

func automationInvalid(message string) error { return ierr.NewError(message).Mark(ierr.ErrValidation) }
