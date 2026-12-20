// SPDX-License-Identifier: Apache-2.0

package login

// Error is a login failure. Its text is fixed: it never holds program output,
// the link, the answer or the content of the sign-in file.
type Error struct {
	Code string
	text string
}

func (e *Error) Error() string { return e.text }

func newErr(code, text string) *Error { return &Error{Code: code, text: text} }

// The failures of a login. Compare with errors.Is.
var (
	ErrProgramMissing = newErr("program_missing", "login program not found")
	ErrNoLink         = newErr("no_link", "login program showed no link")
	ErrLinkRefused    = newErr("link_refused", "login link refused")
	ErrAnswerRefused  = newErr("answer_refused", "login answer refused")
	ErrEndedEarly     = newErr("ended_early", "login program ended early")
	ErrProgramFailed  = newErr("program_failed", "login program failed")
	ErrNoSignIn       = newErr("no_sign_in", "login left no usable sign-in")
	ErrTimedOut       = newErr("timed_out", "login timed out")
	ErrCancelled      = newErr("cancelled", "login cancelled")
)
