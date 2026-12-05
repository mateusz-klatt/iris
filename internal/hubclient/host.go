package hubclient

import "os"

// EffectiveHost uses the resolved profile when the client has one. Simple
// transport configurations can continue to use an operating-system hostname.
func (c *Client) EffectiveHost(hostname func() (string, error)) (string, error) {
	if hostname == nil {
		hostname = os.Hostname
	}
	if c != nil {
		if profile, ok := c.Config.(interface {
			EffectiveHost(func() (string, error)) (string, error)
		}); ok {
			return profile.EffectiveHost(hostname)
		}
	}
	return hostname()
}
