#!/bin/sh

link_sandboxctl_skill() {
    # Link as the account itself so existing home paths keep their permissions.
    for account in dev sandbox root; do
        if ! id "$account" >/dev/null 2>&1; then continue; fi
        runuser -u "$account" -- /bin/sh -c '
            skill=/usr/local/share/sandbox-platform/skills/sandboxctl-guest
            case "$HOME" in /root|/home/*) ;; *) exit 0;; esac
            for dir in "${CODEX_HOME:-$HOME/.codex}/skills" "$HOME/.claude/skills" \
                "${XDG_CONFIG_HOME:-$HOME/.config}/opencode/skills"; do
                link=$dir/sandboxctl-guest
                if [ -e "$link" ] || [ -L "$link" ]; then continue; fi
                if mkdir -p -- "$dir" 2>/dev/null; then
                    ln -sT -- "$skill" "$link" 2>/dev/null || :
                fi
            done
        ' || :
    done
}

link_sandboxctl_skill
