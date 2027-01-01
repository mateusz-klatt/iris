package store

import "context"

// BindExisting looks up a session that is already live, by the selectors of bind, for a caller that
// only reads (ADR 057). It answers and refuses as bind does, but works in a read snapshot and leaves
// nothing behind: it neither expires nor renews a lease, and it records no use of the credential and
// no host mismatch. So it never waits for the writer. It answers only a host-bound credential.
//
// Two sessions that bind would give back are refused here, and their caller has to bind in the ordinary
// way: one whose lease ran out while the hub itself stood still, which bind first credits with that
// time, and a hookless succession child, which bind gives only to a client that opts in.
func (s *Store) BindExisting(ctx context.Context, p Principal, r Request) (map[string]any, error) {
	var out map[string]any
	// Without a MachineUse there is nothing that a caller could write a host mismatch from.
	err := s.readTransact(WithMachineUse(ctx, nil), func(t *transaction) error {
		if err := t.authorizeMachine(p, "bind", r); err != nil {
			return err
		}
		if t.boundHost == "" {
			return hostBindingRequired()
		}
		found, err := t.bind(r)
		if err != nil {
			return err
		}
		out = map[string]any{"execution_id": found["execution_id"], "generation": found["generation"], "repository_id": found["repository_id"]}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}
