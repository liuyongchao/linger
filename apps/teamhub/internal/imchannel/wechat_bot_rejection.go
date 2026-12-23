package imchannel

// Rejection names the check that refused a WeChat Bot dispatch. Reason is a
// fixed code that is safe to return and log: it carries no request content.
type Rejection struct {
	Reason string
	kind   error
}

func (r *Rejection) Error() string { return r.kind.Error() + ": " + r.Reason }

// Unwrap keeps errors.Is matching ErrInvalid, ErrForbidden and ErrConflict.
func (r *Rejection) Unwrap() error { return r.kind }

func reject(kind error, reason string) error { return &Rejection{Reason: reason, kind: kind} }
