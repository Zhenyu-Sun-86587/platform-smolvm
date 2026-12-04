package buildinfo

// GuestClientChecksumFile is installed beside the matched Platform and CLI
// binaries by the self-host installer.
const GuestClientChecksumFile = "guest-sandboxctl.sha256"

// GuestAdapterChecksumFile identifies a matching optional Agent adapter.
const GuestAdapterChecksumFile = "guest-agent-session.sha256"
