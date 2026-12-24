package repo

import "errors"

// The errors a push's pack can fail with, by whose fault and what can be
// done about it, so each reaches the pusher (as git's "remote unpack
// failed") in words that help, and the operator's log in full.

// StoreError is a failure to read or write the store while handling a
// pack: the server's problem, not the pusher's. Nothing was changed.
type StoreError struct{ Err error }

func (e *StoreError) Error() string { return "store: " + e.Err.Error() }
func (e *StoreError) Unwrap() error { return e.Err }

// BadPackError is a pack that is not a valid, complete Git pack.
type BadPackError struct{ Err error }

func (e *BadPackError) Error() string { return "malformed pack: " + e.Err.Error() }
func (e *BadPackError) Unwrap() error { return e.Err }

// ClientReadError is a failure reading the pack from the client: the
// connection dropped or the request was cut short.
type ClientReadError struct{ Err error }

func (e *ClientReadError) Error() string { return "reading the pack from the client: " + e.Err.Error() }
func (e *ClientReadError) Unwrap() error { return e.Err }

// ErrThinPack is a pack with a delta whose base it does not contain.
// Hetchy advertises no-thin, so Git never sends one.
var ErrThinPack = errors.New("thin pack: a delta's base is not in the pack")

// classified reports whether err already says whose fault it is.
func classified(err error) bool {
	var se *StoreError
	var be *BadPackError
	var ce *ClientReadError
	var oe *ObjectTooLargeError
	return errors.As(err, &se) || errors.As(err, &be) || errors.As(err, &ce) ||
		errors.As(err, &oe) || errors.Is(err, ErrThinPack) || errors.Is(err, ErrUploadTooSlow)
}

// badPack marks err, an error found reading a pack, as the pack's fault
// unless it already says otherwise.
func badPack(err error) error {
	if err == nil || classified(err) {
		return err
	}
	return &BadPackError{err}
}
