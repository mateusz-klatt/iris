package store

import "encoding/json"

// sessionListBudget leaves half of the 1 MiB client limit for the rest of the response,
// including the reconcile result when registration is part of a shell call.
const sessionListBudget = 512 << 10

func addSessionLists(out map[string]any, name string, peers, claims []map[string]any) {
	keptPeers, keptClaims := []map[string]any{}, []map[string]any{}
	remaining := sessionListBudget - len("[][]")
	take := func(dst *[]map[string]any, rows []map[string]any, field, value string, match bool) {
		for _, row := range rows {
			if (row[field] == value) != match {
				continue
			}
			// These rows contain only JSON primitives. Count escaping and the separator
			// from the preceding row, when there is one.
			encoded, _ := json.Marshal(row)
			size := len(encoded)
			if len(*dst) > 0 {
				size++
			}
			if size <= remaining {
				*dst = append(*dst, row)
				remaining -= size
			}
		}
	}
	// An Agent has one live Execution, and its name is unique. The claims list already
	// contains only claims of active Executions that survived expiry for this transaction.
	take(&keptClaims, claims, "holder", name, true)
	take(&keptPeers, peers, "state", "active", true)
	take(&keptClaims, claims, "holder", name, false)
	take(&keptPeers, peers, "state", "active", false)
	if n := len(peers) - len(keptPeers); n > 0 {
		out["peers_omitted"] = n
	}
	if n := len(claims) - len(keptClaims); n > 0 {
		out["claims_omitted"] = n
	}
	if len(keptPeers) == len(peers) && len(keptClaims) == len(claims) {
		// Keep the previous name and fence order whenever the lists fit.
		keptPeers, keptClaims = peers, claims
	}
	out["peers"], out["claims"] = keptPeers, keptClaims
}
