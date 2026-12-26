# mujo Lifecycle Hooks

Lifecycle hooks handle the mechanical part of workspace isolation deterministically:

- **`SessionStart` / `SubagentStart` (`session_start.sh`)**: initializes the per-repository Content-Addressed Store (CAS) once under `$HOME/.cache/mujo-hooks` (override with `MUJO_HOOK_ROOT`) and forks a throwaway `mujo` workspace for the session or subagent.
- **`PreToolUse` (`pre_tool_use_guard.sh`)**: deterministically denies direct `edit_file`/`write_file` mutations targeting the original base repository while a `mujo` workspace is active, pointing the agent to the equivalent path inside `<ws>/merged`.
- **`Stop` / `SubagentStop` (`session_stop.sh`)**: automatically unmounts and removes the workspace via `mujo discard` when the session or subagent finishes, preventing leaked `fuse-overlayfs` mounts. Set `MUJO_AUTO_COMMIT=1` to freeze and commit before discarding.

Use hooks for guaranteed isolation and cleanup, and pair them with [skills/mujo/SKILL.md](../skills/mujo/SKILL.md) when the agent needs to compare competing hypotheses or run 3-way merges against local checkpoints.

## Antigravity

Copy `hooks/` into your workspace `.agents/` directory (or merge `hooks.json` into `~/.gemini/config/hooks.json`):

```bash
mkdir -p .agents
cp hooks/hooks.json hooks/session_start.sh hooks/pre_tool_use_guard.sh hooks/session_stop.sh .agents/
chmod +x .agents/session_start.sh .agents/pre_tool_use_guard.sh .agents/session_stop.sh
```

## Claude Code

Wire the same scripts into `SubagentStart` and `SubagentStop` in `.claude/settings.json`:

```json
{
  "hooks": {
    "SubagentStart": [
      {
        "hooks": [
          { "type": "command", "command": "/path/to/mujo/hooks/session_start.sh" }
        ]
      }
    ],
    "SubagentStop": [
      {
        "hooks": [
          { "type": "command", "command": "/path/to/mujo/hooks/session_stop.sh" }
        ]
      }
    ]
  }
}
```

## Environment Variables

- `MUJO_HOOK_ROOT`: base directory for hook stores and workspaces on a local POSIX filesystem (`ext4`, XFS, or APFS; default: `$HOME/.cache/mujo-hooks`).
- `MUJO_DEPS_DIR`: optional read-only shared dependency layer passed to `mujo fork --deps`.
- `MUJO_AUTO_COMMIT`: set to `1` to run `mujo commit --deltas` before `mujo discard` on stop.
- `MUJO_ALLOW_NON_GIT`: set to `1` to allow `session_start.sh` to run outside a `.git` repository directory.
- `MUJO_ACTIVE=1`: set only inside a session managed by an external wrapper. Skips workspace creation and cleanup and allows writes through the pre-tool guard.
- `MUJO_BIN`: explicit path to the `mujo` binary if not on `PATH`.
