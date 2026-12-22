package cloudaccess

import (
	"errors"
	"fmt"
)

func IsOIDCSignInRefused(err error) bool {
	var refusal OIDCSignInRefusedError
	return errors.As(err, &refusal)
}

type OIDCSignInRefusedError struct{ error }

func (e OIDCSignInRefusedError) Error() string {
	return fmt.Sprintf("Auth refused the sign-in session; run 'wendy auth login': %v", e.error)
}

func (e OIDCSignInRefusedError) Unwrap() error { return e.error }
func SignInRefused(err error) error            { return OIDCSignInRefusedError{err} }
