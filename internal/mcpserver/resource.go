package mcpserver

import "github.com/mateusz-klatt/iris/internal/hubclient"

// resourcePath claims a shared resource by its name (ADR 056). It is a route of its own because an
// older hub would ignore the name on the route for paths, and refuse the claim for having no path.
const resourcePath = "/v1/claims/resource"

func olderHubResourceError() error {
	return &hubclient.Error{
		Code:    "unsupported",
		Message: "this hub is older and has no shared resources, so nothing was claimed and no other session knows of your work. Upgrade the hub, or agree with the other sessions over mail",
		Details: map[string]any{},
	}
}

// resourceClaim is the body of a claim on in.Resource. The hub checks the name. A resource is no
// file, so a session outside git may claim one, and no checkout is looked for.
func resourceClaim(b map[string]any, in Input) error {
	if in.Claims != nil || in.Kind != "" || in.Path != "" || in.RepoWide {
		return &hubclient.Error{Code: "bad_request", Message: "pass either resource or a path: resource goes without kind, path, claims and repo_wide"}
	}
	b["resource"] = in.Resource
	b["new"] = in.New
	b["ttl_s"] = in.TTLS
	return nil
}
