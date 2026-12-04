# The managed login supplies a current, attested device stream proof.
case "${SANDBOX_GUEST_BRIDGE_SOURCE_PROOF:-}" in
    ssh.*)
        PATH="/usr/local/share/sandbox-platform/agent-tools/clipboard:$PATH"
        export PATH
        ;;
esac
