package lo

func Contains[T comparable](collection []T, element T) bool {
	for _, item := range collection {
		if item == element {
			return true
		}
	}
	return false
}

func Map[T any, R any](collection []T, iteratee func(item T, index int) R) []R {
	result := make([]R, 0, len(collection))
	for i, item := range collection {
		result = append(result, iteratee(item, i))
	}
	return result
}

func Filter[T any](collection []T, predicate func(item T, index int) bool) []T {
	result := make([]T, 0, len(collection))
	for i, item := range collection {
		if predicate(item, i) {
			result = append(result, item)
		}
	}
	return result
}

func Reduce[T any, R any](collection []T, accumulator func(agg R, item T, index int) R, initial R) R {
	for i, item := range collection {
		initial = accumulator(initial, item, i)
	}
	return initial
}

func Uniq[T comparable](collection []T) []T {
	seen := map[T]bool{}
	result := make([]T, 0, len(collection))
	for _, item := range collection {
		if !seen[item] {
			seen[item] = true
			result = append(result, item)
		}
	}
	return result
}

func ToPtr[T any](value T) *T { return &value }

func FromPtr[T any](value *T) T {
	if value == nil {
		var zero T
		return zero
	}
	return *value
}
