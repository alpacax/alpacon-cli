---
alpacax:
  stack: golang
---

# AGENTS.md

The canonical agent guide for Claude and Codex in this repository. Keep it short: the reasons behind a rule live in the code comment or the guard test it points to, and user-facing behavior lives in README.md.

## Project summary

Alpacon CLI (`alpacon`, alias `ac`) is the command-line client for [Alpacon](https://alpacon.io), the AI-native PAM: people, AI agents and CI/CD reach servers through one identity, and every command is judged at runtime, recorded, and bounded by a scoped work session. Go, [Cobra](https://github.com/spf13/cobra), golangci-lint v2.

- Two command placements are not obvious: `cp` is in `cmd/ftp/`, `user` and `group` are in `cmd/iam/`.
- `install.ps1` is the Windows installer, a release asset run with `irm | iex` inside the user's own shell; `install.Tests.ps1` pins what it may leave in that shell and the release file names it spells out.
- README.md is the user contract: "Output contract", "Exit codes", "When a command is denied", "Work sessions". Change it with the behavior. `REVIEW.md` lists what review flags, including the release-workflow rules (actions pinned by commit SHA).

## Commands

```bash
go build -o alpacon .
go test -race -v -shuffle=on -count=1 ./...   # same as CI
golangci-lint run ./...                        # CI lints the whole tree at the version pinned in .github/workflows/lint.yaml
```

Windows installer, on a Windows machine; PSScriptAnalyzer runs as in `.github/workflows/install-script-tests.yaml`:

```powershell
# powershell is Windows PowerShell 5.1, pwsh is PowerShell 7; Bypass applies to the new process, so to install.ps1 too
powershell -NoProfile -ExecutionPolicy Bypass -File .github/scripts/run-installer-tests.ps1
pwsh -NoProfile -ExecutionPolicy Bypass -File .github/scripts/run-installer-tests.ps1
```

## Guarded by tests

These rules fail CI when broken. Read the test before working around it; its comments say why.

- `api/` and `client/` never call `config.LoadConfig` or the readers built on it (`IsSaaS`, `GetActiveWorkSession`, `GetActiveWorkSessionFor`, `ResolveAuthMethod`), except one `LoadConfig` each in `NewAlpaconAPIClient` and `refreshLocked` (`client/client.go`): `TestConfigIsReadOnlyWhereAllowed` (`api/config_boundary_test.go`).
- An ID reaches a URL path only through `api.RequireID` (caller input), `api.RequireResponseID` (server answer) and `api.IDURL`; a request URL under `api/` is a constant, `BuildURL` with a constant path, `IDURL`, or a URL field decoded from a server response: `TestAPILayerSendsRequestsOnlyToCheckedURLs` (`api/id_boundary_test.go`).
- Every credential-carrying HTTP client comes from `httpclient.New`: `TestNoOtherHTTPClient` (`pkg/httpclient/boundary_test.go`).
- `os.Stderr` is written only through `utils.TrackedStderr()`, and a child process gets `utils.StderrForChild()`; any other use but `os.Stderr.Fd()` or a comparison fails: `TestNoUntrackedStderrWrite` (`utils/stderr_line_boundary_test.go`).
- The access token is read and written only through `ac.AccessToken()` and `SetAccessToken()`: `TestAccessTokenFieldStaysBehindTheAccessors` (`client/token_boundary_test.go`).
- `saveConfig` is called only inside `withConfigLock`: `TestSaveConfigIsOnlyUsedInsideWithConfigLock` (`config/lock_test.go`). The writer table in `TestEveryWriterWaitsForTheLockAndLeavesTheFileAlone` is kept by hand, so a new writer needs a row there.
- A group command run without a subcommand (except `workspace` and its groups, which do real work, and Cobra's `completion`, which prints help and exits 0) prints its help and exits 2 with an error that names no subcommand; an unknown word exits 2 (except under `exec`, `websh` and `completion`): `cmd/group_guidance_test.go`.
- Every exit code constant is listed once in the catalog: `TestCatalogListsEveryExitCodeConstantOnce` (`cmd/commands_test.go`).

## Architecture rules

Nothing enforces these except review.

- **Workspace identity**: code below `cmd/` reads the workspace from `ac.WorkspaceName`, never from a second config read. A command builds its client before it reads the active work session it will send (`worksession.Select` takes the client); a read made before any client exists is only a local check whose answer is never sent.
- **Command tree**: `newRootCmd(newClient, ios)` in `cmd/root.go` builds the whole tree. No `init()` and no package-level command or flag variable under `cmd/`: a constructor `newXCmd(newClient clientFactory, ios *utils.IOStreams)` adds its own children and binds flags to variables declared inside it. `RunE` calls `newClient()`, never `client.NewAlpaconAPIClient()`. A group takes the client factory only when a command under it needs one; `acl` takes only the streams and reaches the workspace through its own seam.
- **Leaf commands**: `RunE: utils.WithExitError(...)`, and the failure is returned as a `utils.ExitError` (`NewExitError`, `NewUsageExitError`, `NewExitErrorWithCode`, the `Envelope` variants, `NewSilentExitError`). Nothing below `RunE` prints the failure or exits; `cmd.Execute()` prints it once and exits. To reword, return a new `ExitError`, not a `fmt.Errorf` wrap.
- **Process exit**: only `cmd.Execute()` ends the process, through `utils.Exit`, which waits for a token refresh to save before `os.Exit`. The two exceptions are `kube`'s second-Ctrl+C callbacks and `utils.reraise` while `$EDITOR` is open; a new exception needs a reason of the same kind added here.
- **Streams**: under `cmd/`, write through `ios` (`ios.PrintTable`, `ios.PrintJSON`, `ios.Info`, `fmt.Fprintln(ios.Out, ...)`), never `os.Stdout`, `fmt.Println` or `utils.OutputFormat`. Only `cmd.Execute()` names `utils.Stdio`. Three leaf commands take no streams: `api` writes through Cobra's `cmd.OutOrStdout()`, and `websh join`/`watch` hand the terminal to a live session. Stdout is data; every message goes to stderr.
- **Output**: root `--output table|json`, no short form (`-o` belongs to subcommand `--out` flags). JSON is pretty-printed with 2-space indent and an empty list prints `[]`, except where a line is the unit: `event wait`/`watch` write one compacted line per event, and a JSON error envelope on stderr is one line. Precedence: the explicit flag, then a nonempty `ALPACON_OUTPUT`, then JSON for a detected agent and table for everyone else. An agent in JSON gets no color, spinners or prompts; a table override changes presentation only.
- **Custom parsing**: `websh` and `exec` set `DisableFlagParsing` and parse their own flags, because every word after the server is the remote command. A refusal from their parser returns `ios.NewParseExitError` with the `--output` it read.
- **Retries after a refusal**: tag only the operation's side-effecting request with `utils.MarkSubmission`; `utils.HandleCommonErrors` retries nothing else. Build callbacks with `mfa.ErrorCallbacks(ac, retry)`, or `mfa.WorkspaceErrorCallbacks(ac, retry)` for anything workspace-wide (role bindings, workspace settings, kube sessions, `alpacon api`). A command whose callbacks genuinely differ, such as `server`, which needs no username handling, builds `utils.ErrorHandlerCallbacks` itself and sets `MFALink` too, or an agent gets no MFA link. A work-session offer goes through `worksession.Selection.Offer`.
- **Writes that may have landed**: never resend an error marked `utils.MarkOutcomeUnknown`, or a raw response with `OutcomeUnknown`; a new retry path checks `utils.IsOutcomeUnknown` first. The exception is a request whose repeat the server answers the same way, sent under `client.WithRepeatable`: starting an upload in parts, asking for its part links and canceling it. The request that starts the transfer is never one. Add the path of a GET that changes state to `isKnownWrite` (`client/write_trace.go`), or it is treated as a read. Where a read can show whether the write landed, attach it with `utils.OutcomeCheck`. Before wording a refusal by its code, return the error as it is when `utils.KeepsOwnWording` is true, or the warning is lost.
- **Wait loops**: pace them with `utils/poll.go` (`NextPollTick`, `NextPollBackoff`, `ThrottleBudget`, `MaxConsecutivePollFailures`), not a fixed tick. Two waits keep a fixed interval on purpose: the MFA waits, a person waiting on a browser, and the poll beside a connected event stream (`finDeliverablePollTick`, 10s).
- **Name lookups**: a `GetXIDByName` backed by a server-side exact-match filter goes through `api.ResolveByName[T]`, which refuses a blank name before any request.
- **Pagination**: `cmd/` never sees pages. Use `api.FetchAllPages[T]` / `FetchAllCursorPages[T]` for whole lists and `FetchPagesUpTo[T]` / `FetchCursorPages[T]` under `--tail`; an audit list whose envelope carries `reach` uses `FetchPagesUpToWithReach[T]`, which keeps the first page's value and reports a later page that disagrees. `--tail N` means the newest N entries.
- **Server refusal fields**: a call site that words a failure itself wraps it with `utils.Reword` so the server's `hint` survives. A server hint replaces the CLI's own sentence for that code; check `utils.RefusalHint` before printing local guidance. Where that hint names a step the route refuses, `utils.ReplaceHint` drops it for the CLI's sentence.
- **Created steps**: a failure after the server created something carries it with `utils.WithCreatedSteps`. A caller that returns the `ExitError` found inside that error, or words a new one, keeps the steps with `ExitError.KeepCreatedSteps`.
- **Hidden target counts**: counts such as `servers_hidden` are `*int` with `omitempty`, so an older server's missing field never becomes `0`. Render names plus count with `utils.JoinReached`; test for a cluster session with `worksession.IsClusterSession`.
- **Deployment type**: guard a Cloud-only or self-hosted-only command with `config.IsSaaS()` before building the client. The refusal reads "This command is only available on Alpacon Cloud workspaces." or "This command is only available for self-hosted workspaces.", plus what to run instead when there is one.
- **Config file** (`~/.alpacon/config.json`, dir `0700`, file `0600`): a writer that decided what to write before a network call compares inside the lock and writes nothing on `ErrWorkspaceChanged` or `ErrLoginChanged`. A file a logout removes is written inside `config.WhileLoggedIn`. Read the package comment in `config/permissions.go` before changing how modes are narrowed.
- **Smaller conventions**: `user@host` targets parse with `utils.ParseSSHTarget`; table rows are `*Attributes` structs printed with `ios.PrintTable`; aliases are `ls`→`list`, `delete`→`rm`, `describe`→`desc`, plus a semantic alias per group (`workspace`→`ws`).

## Exit codes

Scripts, CI and agents branch on these; keep them stable. README "Exit codes" has the full contract, constants are in `utils/error.go`.

`0` success · `1` the command line was valid and something else failed (not logged in, missing permission, lookup miss, server refusal, network) · `2` usage error: a flag or argument the command rejected · `3` WorkSession gate denied · `4` pending approval, outcome still open · `5` server busy · `6` approval not granted · `7` purpose required · `8` newer release exists (`update --check` only) · `9` MFA required (`kube mfa`) · `10` command still running when the CLI stopped waiting (`exec`, Websh command mode, `exec logs --wait`) · `11` held behind the previous plan step (`exec`, Websh command mode).

- Exit 2 comes from Cobra's own parse errors, the usage constructors (`NewUsageExitError`, `NewUsageEnvelopeExitError`, `NewParseExitError`), and an error carrying the local mark `utils.MarkUsageError`, which every exit-1 constructor promotes to 2. A server answer coded `usage_error` still exits 1.
- These prompts check for a terminal and exit 2 in a non-interactive run, naming the flag that answers them: `--yes` (`error_code` `confirmation_required`), `server create`'s `--platform` and `--token`, `user invite`'s email, `login`'s HOST, the `work-session create` and `extend` flags, `kube login`'s `--purpose`, `--scope` and `--duration` when it creates a WorkSession, `revoke create`'s `--certificate` and `--reason`, and `edit`'s `--force`. Any other prompt reads stdin and exits 1 on no input; a missing username exits 1 with `user_username_required` and names `alpacon username set <name>`; in agent mode a prompt guarded by `AgentInputError` exits 2 and names the input that answers it, or sends a person to table mode.

## Code style

Function doc comments state the operation before parameters or return values. Comments are in English.

### `Use` strings

- UPPERCASE for user-supplied positional values (`SERVER`, `SOURCE...`), lowercase for literal tokens, `[]` for optional, `...` for repeatable.
- Leave `[flags]` out; Cobra appends it. Write it only where flags must come before the arguments (`websh`, `exec`, `tunnel`), with a one-line comment beside the `Use`. Never spell individual flags into `Use`.

```go
Use: "websh [flags] [USER@]SERVER [COMMAND...]"
Use: "cp SOURCE... DESTINATION"
Use: "exec [flags] [USER@]SERVER [--] [COMMAND...]"
Use: "tunnel [flags] SERVER [-- COMMAND...]"
Use: "records SESSION_ID"
```

### Cobra fields

- `Short`: starts with a verb, under 50 characters. `Long`: documents `user@host` where supported.
- `Example`: realistic values (`my-server`). A resource ID in an `Example`, a `Long` or a usage error is `550e8400-e29b-41d4-a716-446655440000`, a second one `3f1c9a2e-7b4d-4e8a-9c6f-0d2b5e8a1f47`; never `abc123`, `ses-…` or `apr-…`. Argument names stay UPPERCASE in prose and errors (`invalid JOB_ID %q`).

### Errors

Deferred closes use the named discard, `defer func() { _ = resp.Body.Close() }()`; an intentionally ignored write is `_, _ = w.Write(b)`.

## Tests

- Table-driven with testify; every struct case table runs its cases under `t.Run`. Case names carry no regex metacharacters and are never empty.
- Call `t.Parallel()` first unless the test touches process-wide state (`t.Setenv`, `t.Chdir`, a stdout/stderr swap, `utils.OutputFormat`, a package-level seam it reassigns) or shares a Cobra command with another test. Helper-process tests and tests whose subject is a timing window stay serial.
- A test that waits on a timer runs under `testing/synctest` when everything blocks only on channels, timers and `sync.Cond`; serve HTTP or WebSocket there with `testutil.NewPipeServer`. Where the code already takes a clock seam (`fakePollClock`, `pollSeams`), use it instead. Stay on the real clock when the bubble would hold an `httptest.Server`, an OS pipe, a child process or a contended mutex; a pipe that only captures output goes around `synctest.Test`, not inside it. Build times inside the bubble.
- Extract command logic into helpers (e.g. `exec.ParseRemoteExecArgs`) and unit-test them directly.
- Command tests build their own command with the constructors and use `pkg/cmdtest` (`Server`, `Fake.Factory`, `NoClient`, `Run`, `RunCaptured`, `RunJSON`) on `utils.TestIOStreams()`. A test of a helper that takes streams reads their buffers instead of swapping `os.Stdout` or setting `utils.OutputFormat`. Code below `cmd/` (Websh and tunnel sessions, the MFA and username prompts, `utils` prompts, spinners, `WarnThrottled`) still writes to the process streams, so only a process-stream capture such as `testutil.CaptureOutput` sees those lines. API tests use `httptest.NewServer` with a minimal `*client.AlpaconClient`.
- Assertions: `require` when later lines depend on the result, `assert` otherwise; never `require` or `t.Fatalf` inside a handler or goroutine (report with `t.Errorf`, answer 500, return). Prefer `assert.Equal` on a whole known path to a `HasSuffix` wrapped in `True`. No message that restates the assertion; a `True`/`False` message carries the operand. JSON passthrough is one `JSONEq` over the whole body.

## Public repository

Everything here is public: comments, fixtures, assertion messages, help text, README.md and this file.

- Never name private AlpacaX internals: private repositories and their paths, private function or setting names, commit hashes, `alpacax/<private-repo>#N` links, internal document numbers, the server's framework or configuration (rate-limit values included), non-public regions or hosts, internal workspace names, people. Check `gh repo view alpacax/<name> --json visibility` before naming another repository.
- Describe only the wire contract the CLI relies on: status codes, error codes, JSON fields, routes, headers ("the server returns 402 with `gate: plan`"). State a rule from an internal document as the rule, without citing it.
- Fixtures use `us1`, `ap1` or a fictional region such as `zz9`, and neutral names such as `my-server` or `alice`. A bare `#N` is this repository's issue.

## Writing conventions

- Sentence case for headings, `Short` and descriptions.
- **Alpacon** the platform, `alpacon` the binary, **Websh** in prose (never "WebSH"), **Alpamon** the agent, **Auth0**.
- User-facing deployment names: "self-hosted workspaces" (never OnPrem), "Alpacon Cloud workspaces" (never SaaS or cloud).
- `alpacon acl` wording follows the web console: "Pre-approved commands", "Command ACL admin", "command pre-approval ledger".
- Em dashes take no spaces: `word—word`.

## Traps that bit before

- **Raising the golangci-lint pin** can add `modernize` findings in files nobody touched; the PR that raises the pin fixes them.
