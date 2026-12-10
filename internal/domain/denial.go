package domain

// Denial carries the status to answer with — 401 credential, 402 credit, 403 grant, 429 rate limit
// or full engine, 503 model or store — so a handler translates one type instead of each service's
// own errors. A store failure is a 503 Denial too: to the caller it is the same answer, and the why
// goes in the log.
type Denial struct {
	Status int
	Reason string
	// Detail is what the log lines add to Reason. The caller is not told.
	Detail string
	// RetryAfter is the seconds until the same request could pass; 0 names none.
	RetryAfter int
	Cause      error
}

// Error is the denial as the log has it: Reason, then Detail. A caller is answered with Reason.
func (d Denial) Error() string {
	if d.Detail == "" {
		return d.Reason
	}
	return d.Reason + " " + d.Detail
}

func (d Denial) Unwrap() error { return d.Cause }

func Deny(status int, reason string) Denial { return Denial{Status: status, Reason: reason} }

// StoreError is the 503 for a store call that failed, carrying why.
func StoreError(reason string, cause error) Denial {
	return Denial{Status: 503, Reason: reason, Cause: cause}
}
