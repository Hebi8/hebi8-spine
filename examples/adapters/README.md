# Launching a local session

Hook stdin supplies the native session ID and workspace. The launcher can correlate the Hook and the stdio server even when the host omits its native environment variables. For example, merge these keys into the Spine configuration.

```json
{
  "host_session_id_envs": ["EXAMPLE_SESSION"],
  "host_instance_id_envs": ["EXAMPLE_LAUNCH"],
  "parent_session_id_envs": ["EXAMPLE_PARENT"]
}
```

1. Supply the same logical session ID and fresh launch nonce to both processes. The environment names above are placeholders. Allow them through any child environment allowlist. Clear inherited session variables before launching an independent or nested client. Use a new nonce for each concurrent instance, including workers with their own stdio server.
2. Keep the pair stable only for generations deliberately sharing a logical session and connection. A new main Hook with this pair advances the binding. A worker Hook cannot advance the main binding. Send `source: "resume"` on a main SessionStart to explicitly return to a replaced native session in the same instance. A repeated startup or compact event cannot switch it back. A parent reference is for tracing. A standalone worker can explicitly set `H8S_MODE=worker`. Use `H8S_MODE=off` for both processes to disable the session.
3. On Linux and macOS the CLI also supports a shared launcher process, identified by PID and kernel start information, skipping one shell wrapper. If one side lacks the logical ID, one unambiguous binding on that exact launcher is sufficient. Use explicit correlation if the host multiplexes sessions or spawns through different helpers. A directory cannot identify the caller. For a fixed manual launch, `h8s mcp --session-key codex:sample --scope repo:example/project --domain work` supplies operator defaults and a read ceiling.
4. Preserve the original tool name, arguments, successful text result, message order and truncation flags in the archive. If the client omits results, a bound host can forward a unique opaque string call ID of at least 16 bytes as the JSON-RPC request ID and record the same value in the tool call's `call` field. The queued operation retains only its digest. Sequential request counters cannot serve as evidence. Without a verifiable call boundary the operation remains pending.

## Applying a confirmed dispatch policy

Keep one effective policy in the host's own role or task defaults. Record the human decision and applicable conditions in Spine. The host should read that policy at task creation, check its validity window and timezone, apply the user's one-off override, resolve the worker, reviewer and permission settings, then compare the created task with the requested parameters. Surface a mismatch or launch failure for a decision. A quota indicator by itself cannot change an approved assignment.

Global behavior stays in host instructions. Project conventions stay in the repository. The opening can surface recent preferences and work keys, but its space limit makes it unsuitable as the sole source of execution settings.
