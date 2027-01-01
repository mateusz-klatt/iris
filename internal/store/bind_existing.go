package store

import "context"

// BindExisting looks up a session that is already live, by the selectors of bind, for a caller that
// only reads (ADR 057). It answers and refuses as bind does, but works in a read snapshot and leaves
// nothing behind: it neither expires nor renews a lease, and it records no use of the credential and
// no host mismatch. So it never waits for the writer.
//
// It answers only a host-bound credential, and refuses any other before it looks at a session: what bind
// says to one of those depends on the session that the request names.
//
// Two sessions that bind would give back are refused here, and their caller has to bind in the ordinary
// way: one whose lease ran out while the hub itself stood still, which bind first credits with that
// time, and a hookless succession child, which bind gives only to a client that opts in.
func (s *Store) BindExisting(ctx context.Context, p Principal, r Request) (map[string]any, error) {
	var out map[string]any
	// Without a MachineUse there is nothing that a caller could write a host mismatch from.
	err := s.readTransact(WithMachineUse(ctx, nil), func(t *transaction) error {
		if err := t.needHostToken(p); err != nil {
			return err
		}
		if err := t.authorizeMachine(p, "bind", r); err != nil {
			return err
		}
		found, err := t.bind(r)
		if err != nil {
			return err
		}
		// The session ID is for the caller's own check against the files of its host. A handle and a client
		// process don't say which session they name.
		out = map[string]any{}
		for _, field := range []string{"execution_id", "generation", "repository_id", "session_id"} {
			out[field] = found[field]
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

// needHostToken refuses a credential that isn't bound to a host. Its answer depends on nothing else.
func (t *transaction) needHostToken(p Principal) error {
	if p.Kind != HostPrincipal {
		return hostBindingRequired()
	}
	host, err := t.activeTokenHost(p.CredentialDigest)
	if err == nil && host == "" {
		err = hostBindingRequired()
	}
	return err
}
