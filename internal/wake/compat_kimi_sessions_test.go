//go:build compat

package wake

func init() {
	compatPinKimiSessions = pinKimiSessions
}
