package market

// Test-only seams. This file is compiled ONLY by `go test`, so nothing here
// exists in a production binary. Review finding D-8: the public client's host
// override must not be reachable from production code.

// newTestPublicClient aims a public client at a loopback test server.
func newTestPublicClient(base string) (*PublicClient, error) {
	return newPublicClientForTestBase(base)
}
