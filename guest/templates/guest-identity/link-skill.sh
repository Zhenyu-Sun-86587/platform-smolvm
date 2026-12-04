#!/bin/sh

link_sandboxctl_skill() {
    # Link as the account itself so existing home paths keep their permissions.
    for account in dev sandbox root; do
        if ! id "$account" >/dev/null 2>&1; then continue; fi
        runuser -u "$account" -- /bin/sh -c '
            case "$HOME" in /root|/home/*) ;; *) exit 0;; esac
            for dir in "${CODEX_HOME:-$HOME/.codex}/skills" "$HOME/.claude/skills" \
                "${XDG_CONFIG_HOME:-$HOME/.config}/opencode/skills"; do
                if ! mkdir -p -- "$dir" 2>/dev/null; then continue; fi
                for name in sandboxctl-guest sandboxctl-automation sandboxctl-desktop; do
                    skill=/usr/local/share/sandbox-platform/skills/$name
                    link=$dir/$name
                    if [ ! -r "$skill/SKILL.md" ] || [ -e "$link" ] || [ -L "$link" ]; then continue; fi
                    ln -sT -- "$skill" "$link" 2>/dev/null || :
                done
            done
        ' || :
    done
}

link_sandboxctl_skill
