package actions

import (
	"fmt"
	"reflect"
	"slices"
	"strings"
	"sync"

	ierr "github.com/flexprice/flexprice/internal/errors"
	"github.com/flexprice/flexprice/internal/validator"
	playground "github.com/go-playground/validator/v10"
)

// validateStruct runs the validate tags and reports each failure at its JSON path.
func validateStruct(in any) ierr.FieldErrors {
	err := validator.GetValidator().Struct(in)
	if err == nil {
		return nil
	}

	var playgroundErrs playground.ValidationErrors
	if !ierr.As(err, &playgroundErrs) {
		return ierr.FieldErrors{ierr.NewFieldError("input", "is invalid.")}
	}

	t := reflect.TypeOf(in)
	fieldErrors := make(ierr.FieldErrors, 0, len(playgroundErrs))
	for _, fe := range playgroundErrs {
		fieldErrors = append(fieldErrors, ierr.NewFieldError(jsonPath(t, fe.StructNamespace()), tagReason(fe)))
	}
	return fieldErrors
}

func tagReason(fe playground.FieldError) string {
	switch fe.Tag() {
	case "required":
		return "is required."
	case "email":
		return "must be a valid email address."
	case "len":
		return fmt.Sprintf("must be %s characters long.", fe.Param())
	case "oneof":
		return "must be one of " + strings.Join(strings.Fields(fe.Param()), ", ") + "."
	default:
		return "is invalid."
	}
}

// jsonPath turns a validator namespace such as ChangePlanInput.Create.BillingPeriod into create.billing_period.
func jsonPath(t reflect.Type, namespace string) string {
	parts := strings.Split(namespace, ".")
	names := make([]string, 0, len(parts))

	for _, goName := range parts[1:] {
		t = DerefType(t)
		f, ok := structFields(t)[goName]
		if !ok {
			names = append(names, goName)
			continue
		}
		names = append(names, JSONName(f))
		t = f.Type
	}
	return strings.Join(names, ".")
}

var fieldsByGoName sync.Map // reflect.Type -> map[string]reflect.StructField

// structFields indexes a struct's visible fields, promoted ones included, by Go name.
func structFields(t reflect.Type) map[string]reflect.StructField {
	if cached, ok := fieldsByGoName.Load(t); ok {
		return cached.(map[string]reflect.StructField)
	}
	if t.Kind() != reflect.Struct {
		return nil
	}
	fields := map[string]reflect.StructField{}
	for _, f := range reflect.VisibleFields(t) {
		fields[f.Name] = f
	}
	cached, _ := fieldsByGoName.LoadOrStore(t, fields)
	return cached.(map[string]reflect.StructField)
}

// checkEnum reports a non-empty value outside allowed.
func checkEnum[T ~string](fieldErrors ierr.FieldErrors, path string, value T, allowed []T) ierr.FieldErrors {
	if value == "" || slices.Contains(allowed, value) {
		return fieldErrors
	}

	names := make([]string, len(allowed))
	for i, v := range allowed {
		names[i] = string(v)
	}
	return append(fieldErrors, ierr.NewFieldError(path, "must be one of "+strings.Join(names, ", ")+"."))
}

// jsonFieldNames lists the JSON names of a struct's fields.
func jsonFieldNames(t reflect.Type) []string {
	t = DerefType(t)
	names := make([]string, 0, t.NumField())
	for i := range t.NumField() {
		if name := JSONName(t.Field(i)); name != "-" {
			names = append(names, name)
		}
	}
	return names
}

func JSONName(f reflect.StructField) string {
	name, _, _ := strings.Cut(f.Tag.Get("json"), ",")
	if name == "" {
		return f.Name
	}
	return name
}

func DerefType(t reflect.Type) reflect.Type {
	for t.Kind() == reflect.Pointer {
		t = t.Elem()
	}
	return t
}
