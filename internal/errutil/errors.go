package errutil

import "errors"

// Join preserves the original error when only one operation failed.
func Join(errs ...error) error {
	var first error
	for _, err := range errs {
		if err == nil {
			continue
		}
		if first != nil {
			return errors.Join(errs...)
		}
		first = err
	}
	return first
}

// Without removes ignored causes without silencing independent failures.
func Without(err error, ignored ...error) error {
	for _, target := range ignored {
		if !errors.Is(err, target) {
			continue
		}
		group, ok := errors.AsType[interface {
			error
			Unwrap() []error
		}](err)
		if !ok {
			return nil
		}
		causes := group.Unwrap()
		kept := make([]error, 0, len(causes))
		for _, cause := range causes {
			kept = append(kept, Without(cause, ignored...))
		}
		return Join(kept...)
	}
	return err
}
