package outpost

// The public halves of Ronja's two outpost release signing keys, base64 of
// the 32-byte ed25519 key. An outpost takes a release only when its checksums
// are signed by one of them; there are two so that one can be replaced while
// the other still opens every outpost installed. The private halves live in
// AWS KMS and never leave it; cli/README.md, "The release signing keys", says
// how the public halves are read from there.
//
// backend/lib/clirelease/releasekeys.go holds the same two values, and a test
// there fails when they differ. They are vars, not consts, only so the service
// tests in .github/workflows/cli_test.yml can stamp a test key with -ldflags -X.
var (
	releaseKeyPrimary = "cryIGtnCcCeBf/4iUj0o/9RH2Tvs2xQipmaz83tSXds="
	releaseKeyBackup  = "RxzV2gnvQqLAlVz7JX9T7WoN/+lFVDIVOdrSy1/sPF4="
)
