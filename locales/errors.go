package locales

// Keep sentinel identity stable while the displayed language changes.
type messageError struct{ message func() string }

func (e *messageError) Error() string { return e.message() }

func NewError(message func() string) error { return &messageError{message} }
