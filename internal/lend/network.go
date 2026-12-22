package lend

// NetworkDigest returns a function that digests the local addresses a direct
// attempt would gather from ("" while there is none), or nil when direct has
// no such digest or the lease is relay-only: forced relay never enumerates
// interfaces.
func NetworkDigest(direct DirectProvider, token GrantedPath) func() string {
	w, ok := direct.(interface {
		LocalInterfaces(GrantedPath) (string, error)
	})
	if !ok || !token.Valid() || token.EffectiveTransport() == TransportRelay {
		return nil
	}
	return func() string {
		d, err := w.LocalInterfaces(token)
		if err != nil {
			return ""
		}
		return d
	}
}
