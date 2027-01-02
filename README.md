# Alpacon CLI

[![Go Version](https://img.shields.io/github/go-mod/go-version/alpacax/alpacon-cli)](https://go.dev/)
[![License: MIT](https://img.shields.io/badge/License-MIT-blue.svg)](https://github.com/alpacax/alpacon-cli/blob/main/LICENSE)
[![Latest Release](https://img.shields.io/github/v/release/alpacax/alpacon-cli)](https://github.com/alpacax/alpacon-cli/releases)

`Alpacon CLI` is the command-line client for [Alpacon](https://alpacon.io), the AI-native PAM. With Alpacon, humans, AI agents, and CI/CD pipelines reach and operate your entire fleet through a single identity—and every command they run is judged at runtime, recorded, and bounded by a scoped work session. Three guarantees:

1. **A gate, not a credential.** After login, a **work session** is the first thing required—nothing reaches your servers without one. Sessions are scoped (servers, commands, time window).
2. **Damage containment.** Every command is judged at runtime against the session's scope. If a credential leaks or an AI client is compromised, what the attacker can do is bounded by the session, not by what the credential could touch on its own.
3. **One audit shape.** Everything inside a session is recorded—same timeline whether the actor is human, AI agent, or CI/CD pipeline.

This CLI lets you drive your Alpacon workspace from the terminal: open a work session, then Websh into a server, exec remote commands, transfer files, create TCP tunnels, and manage API tokens with command/server/file ACLs. Login is browser-based (OAuth + MFA); everything else stays in the terminal. Built for engineers, AI coding agents (Claude Code, GitHub Copilot, Cursor, Codex CLI, Gemini CLI), and CI/CD platforms.

## Architecture

- **Alpacon Server**—the AI-native PAM control plane. Web console with simple OAuth + MFA login. Centralized RBAC, runtime command judgment, session recording, and 100% audit. Sign up at [alpacon.io](https://alpacon.io).
- **[Alpamon](https://github.com/alpacax/alpamon)**—open-source agent installed on managed servers. Outbound-only connection (no inbound ports, no firewall changes); enforces server-side decisions locally.
- **Alpacon CLI** (this repository)—command-line client for your Alpacon workspace.

## Documentation

For production usage, see the [official documentation](https://docs.alpacax.com/reference/cli/). This README is the engineering / contribution guide.

## Installation

> [!IMPORTANT]
> Building from source is for development. For production, use the package managers below or pre-built binaries from [Releases](https://github.com/alpacax/alpacon-cli/releases).

### macOS (Homebrew)
```bash
brew install alpacax/alpacon/alpacon-cli
brew upgrade alpacon-cli   # update
```

### Linux

Install `curl` and CA certificates and allow HTTPS access to `packages.alpacax.com`. Before changing repositories, run the check for your distribution. If it fails, keep your current settings.

- On Debian 12 or Ubuntu 24.04, run `apt-get --error-on=any --print-uris update` to check that APT supports `--error-on=any`.
- On Rocky Linux 9 or Amazon Linux 2023, run `dnf --version` to check that DNF is installed.

> [!NOTE]
> **Moving from Packagecloud?** Check that the old file lists only the Alpacon CLI repository. Then append `.disabled` to its name. In the example below, replace the line starting with `apt-get install` or `dnf install` with the upgrade command in the table.
>
> If setup or the upgrade fails, append `.disabled` to the new file (`alpacon.list` or `alpacon.repo`) if it exists and restore the old filename. An upgrade can finish without installing a newer version. Check the installed version with `dpkg-query -W alpacon` or `rpm -q alpacon` before deleting the old file.

| Package manager | Old source file | Upgrade command |
| --- | --- | --- |
| APT | `/etc/apt/sources.list.d/alpacax_alpacon_any.list` or `/etc/apt/sources.list.d/alpacax_alpacon.list` | `apt-get install -y --only-upgrade alpacon` |
| DNF | `/etc/yum.repos.d/alpacax_alpacon_rpm_any.repo` or `/etc/yum.repos.d/alpacax_alpacon.repo` | `dnf upgrade -y alpacon --refresh --setopt=reposdir="$tmp" --setopt=alpacon-cli.skip_if_unavailable=0` |

#### Debian and Ubuntu (APT)

```bash
sudo bash <<'EOF'
set -euo pipefail
key=$(mktemp)
trap 'rm -f "$key"' EXIT
curl -fsSL --proto '=https' --proto-redir '=https' --tlsv1.2 https://packages.alpacax.com/apt/cli/alpacon-archive-keyring.gpg -o "$key"
echo "778f4fee24a9e4e4b3a0aee700d1fdd278b022d725afb727bb15d49dae9d1535  $key" | sha256sum -c -
install -D -m 0644 "$key" /usr/share/keyrings/alpacon-archive-keyring.gpg
rm -f "$key"
trap - EXIT
echo 'deb [signed-by=/usr/share/keyrings/alpacon-archive-keyring.gpg] https://packages.alpacax.com/apt/cli/ any main' > /etc/apt/sources.list.d/alpacon.list
apt-get --error-on=any update
apt-get install -y alpacon
EOF
```

For later updates, run `sudo apt-get --error-on=any update && sudo apt-get install -y --only-upgrade alpacon`.

#### Rocky Linux and Amazon Linux (DNF)

DNF verifies the signature on this repository's metadata. Individual RPMs are unsigned.

If DNF cannot reach the CLI repository when refreshing metadata, `dnf upgrade` skips CLI updates and continues updating other packages. The install command below and the upgrade command in the table stop with an error in that case.

The commands verify the key's SHA-256 checksum before DNF uses the local copy. The new repository ID, `alpacon-cli`, keeps DNF from reusing keys cached for `alpacon`.

If `/etc/yum.repos.d/alpacon.repo` still contains `gpgkey=https://...` or `skip_if_unavailable=0`, run the block again. It replaces the file automatically after DNF succeeds. If the command fails, rename the old file to `alpacon.repo.disabled` before running DNF again.

```bash
sudo bash <<'EOF'
set -euo pipefail
tmp=$(mktemp -d /etc/yum.repos.d/.alpacon.XXXXXXXX)
trap 'rm -f "$tmp/key" "$tmp/alpacon.repo"; rmdir "$tmp"' EXIT
curl -fsSL --proto '=https' --proto-redir '=https' --tlsv1.2 https://packages.alpacax.com/yum/cli/RPM-GPG-KEY-alpacon -o "$tmp/key"
echo "1de7ffa16048a43ee12ea32166f5f6a0291b1f0fee3e71dbe3f4b1c57c59beda  $tmp/key" | sha256sum -c -
install -D -m 0644 "$tmp/key" /etc/pki/rpm-gpg/RPM-GPG-KEY-alpacon
cat > "$tmp/alpacon.repo" <<'REPO'
[alpacon-cli]
name=alpacon
baseurl=https://packages.alpacax.com/yum/cli/$basearch
enabled=1
repo_gpgcheck=1
gpgcheck=0
gpgkey=file:///etc/pki/rpm-gpg/RPM-GPG-KEY-alpacon
skip_if_unavailable=1
REPO
chmod 0644 "$tmp/alpacon.repo"
dnf install -y alpacon --refresh --setopt=reposdir="$tmp" --setopt=alpacon-cli.skip_if_unavailable=0
mv -fT "$tmp/alpacon.repo" /etc/yum.repos.d/alpacon.repo
EOF
```

For later updates, run `sudo dnf upgrade alpacon --refresh --setopt=alpacon-cli.skip_if_unavailable=0`.

### Windows
```powershell
irm https://github.com/alpacax/alpacon-cli/releases/latest/download/install.ps1 | iex
```

Installs to `%LOCALAPPDATA%\Alpacon\bin` and puts that directory on your user `PATH`—no administrator rights needed. Windows 10 and 11 carry everything it needs; on anything older, PowerShell 5.0 is the floor, since that is where `Expand-Archive` arrives. The execution policy does not have to be relaxed, because `iex` runs a string rather than a script file. A device policy that forces constrained language mode does block it, and it says so instead of failing halfway. After an install or an update, the shell you ran it in can use `alpacon` right away; terminals that were already open need a restart. Run the same command again to update, or to put that directory back on your `PATH` after something else removed it. `alpacon update` updates this install as well, since no package manager owns a binary the script placed.

The script is piped straight into `iex`, so you run it without reading it first. To look before you run, open a release on [Releases](https://github.com/alpacax/alpacon-cli/releases), download `install.ps1` and `alpacon-<version>-checksums.sha256` from it, compare the file's SHA256 against the `install.ps1` line in that checksums file, and then run the file. Both come from the same release, so this proves the download arrived intact—not that the release itself is what we meant to publish.

`irm | iex` cannot pass arguments, so pass `-Version` to pin a release, or `-Force` to reinstall the version you already have, through a script block:

```powershell
&([scriptblock]::Create((irm https://github.com/alpacax/alpacon-cli/releases/latest/download/install.ps1))) -Version 1.10.0
&([scriptblock]::Create((irm https://github.com/alpacax/alpacon-cli/releases/latest/download/install.ps1))) -Force
```

Pre-built `.zip` archives for 64-bit x86 and for ARM stay on [Releases](https://github.com/alpacax/alpacon-cli/releases). There is no 32-bit x86 build, and the installer says so rather than guessing.

### Docker
```bash
docker run --rm -it alpacax/alpacon-cli version
```

### Build from source
```bash
git clone https://github.com/alpacax/alpacon-cli.git
cd alpacon-cli
go build && sudo mv alpacon-cli /usr/local/bin/alpacon
```

### Updating

`alpacon update` brings the CLI to the latest release. A binary built from source has the version `dev`, which matches no release, so the command refuses it and says so—build with GoReleaser or install a released build to use it. A binary you placed yourself is downloaded, verified against the release's SHA-256 checksums, and replaced in place; the old binary is kept beside it until the replacement succeeds—on Windows, where a running executable stays locked, it is kept as `alpacon.exe.old.<timestamp>` and removed by the next update. A binary a package manager or a version manager owns is never overwritten—the command prints how to update through that tool and exits `1`, leaving the upgrade to you. If the ownership question cannot be answered at all—`rpm -qf` takes a read lock on the rpm database, so it is killed when another package transaction holds it—the binary is left alone rather than assumed unowned, and the command says to retry once that transaction has finished. Homebrew, deb and rpm get the exact command; mise and asdf are named without one, since the command depends on how the tool was set up. While it runs it holds `.alpacon-update.lock` beside the binary, so two updates cannot replace the same file at once; the file stays there afterwards and is safe to leave alone. The command only moves forward: a build ahead of the latest release, such as a release candidate, is left alone rather than downgraded. `alpacon update --check` reports whether a newer release exists and installs nothing, exiting `8` when there is one. On Windows it also puts the install script's record of the installed version back in step, so the script and the command can be mixed without one of them acting on a version that is no longer there.

If the binary or its directory is group- or world-writable, the update says so on stderr rather than narrowing anything—re-permissioning what you set up is your call. The directory is the one that usually matters: replacing a file is a rename, which needs no permission on the file itself, so a `0755` root-owned `alpacon` inside a `0775` directory can still be swapped by anyone in that group. Close it with `chmod go-w`.

`alpacon version --output json` prints one object on stdout with `version`, `latest`, `update_available`, and `release_url`. `alpacon update --check --output json` prints one object with the same fields and exits `0` when current or `8` when a newer release is available. `update_available` is `true` only when `alpacon update` has a newer release to install, so a `dev` build reports `false`. When the latest release cannot be fetched, `latest` and `release_url` are `null`, a warning goes to stderr, and the command still exits `0`—branch on `alpacon update --check` instead.

#### What the checksum and the attestation do and do not prove

`alpacon update` compares SHA-256 checksums and nothing else. That comparison proves the archive arrived intact and matches the checksums file the release publishes; it proves nothing about who published either, because both come from the same release. Anyone who could write to a release—a leaked token, a compromised account, a poisoned release workflow—could upload a trojaned archive together with a checksums file that matches it, and the update would install it. Teaching the CLI to verify the publisher is tracked in [#412](https://github.com/alpacax/alpacon-cli/issues/412).

Every release published since provenance was added to the release workflow does carry a [build provenance attestation](https://docs.github.com/actions/security-for-github-actions/using-artifact-attestations/using-artifact-attestations-to-establish-provenance-for-builds), which the update does not read but you can. The Docker image joined the attested set later than the archives and packages, so an older image carries no record where an archive from the same release does. The release workflow signs each archive and package with a short-lived certificate minted from its own GitHub identity, and the signature is recorded in a public transparency log—so a release published any other way cannot be made to verify, and one published this way leaves a record nobody can quietly remove. A release older than that carries no record rather than a bad one, and `gh attestation verify` reports it as a `404`.

To check out of band, compare `alpacon version` against the [Releases](https://github.com/alpacax/alpacon-cli/releases) page, and verify the archive yourself before installing it:

```bash
# The archive is .tar.gz everywhere but Windows, which ships .zip.
curl -LO https://github.com/alpacax/alpacon-cli/releases/download/v<version>/alpacon-<version>-<os>-<arch>.tar.gz
curl -LO https://github.com/alpacax/alpacon-cli/releases/download/v<version>/alpacon-<version>-checksums.sha256
sha256sum --check --ignore-missing alpacon-<version>-checksums.sha256

# Who built it, from which commit. Needs the GitHub CLI.
gh attestation verify alpacon-<version>-<os>-<arch>.tar.gz \
  --repo alpacax/alpacon-cli \
  --signer-workflow alpacax/alpacon-cli/.github/workflows/release.yaml
```

The Docker image carries the same attestation, keyed to the digest of the manifest GoReleaser pushed rather than to a file:

```bash
gh attestation verify oci://index.docker.io/alpacax/alpacon-cli:<version> \
  --repo alpacax/alpacon-cli \
  --signer-workflow alpacax/alpacon-cli/.github/workflows/release.yaml
```

Provenance still answers only who built the artifact, never what went into it: a dependency or an action compromised upstream is built by the real workflow and gets a valid attestation. Pinning every action to a commit SHA is what narrows that, and the workflows do.

#### If a Windows update is killed mid-replace

Windows refuses to overwrite a running executable, so the update copies the new binary in as `alpacon.exe.staged.<timestamp>`, renames the old one aside as `alpacon.exe.old.<timestamp>`, and renames the staged copy into place. A process killed between those two renames leaves no `alpacon.exe` and both of the others beside it. Nothing recovers automatically, because the binary that would run the next update is the one that went missing.

The staged copy is the new release and was already checksum-verified, so finishing the update is usually what you want:

```powershell
Rename-Item alpacon.exe.staged.<timestamp> alpacon.exe
Remove-Item alpacon.exe.old.<timestamp>
```

To go back to the version you had instead, rename `alpacon.exe.old.<timestamp>` and delete the staged copy. Either way the next update sweeps whichever one you leave.

On an install the Windows script placed, running the one-liner again is the easier way out: it finds no `alpacon.exe`, treats the directory as empty and installs the latest release. The two leftover files stay where they are, and the next `alpacon update` sweeps them.

## Quick start

```bash
# 1. Check current login + workspace.
#    Run 'alpacon login' or 'alpacon workspace switch' if not logged in or in the wrong place.
$ alpacon

# 2. Confirm identity and whether a work session is required.
$ alpacon whoami

# 3. Open a scoped work session (browser login or personal API token).
$ alpacon work-session create \
    --purpose "describe the task" \
    --scope command,websh \
    --server <server> \
    --expires-in 1h \
    --use --wait          # --wait-approval 30m waits longer (default 5m)

# 4. Operate within the session.
$ alpacon exec <server> "uptime"
$ alpacon cp ./file.txt <server>:/tmp/

# Browser login also supports interactive Websh and tunnels.
$ alpacon websh <server>
$ alpacon tunnel <server> -l 9000 -r 8082

# An AI agent replaces steps 3 and 4. Choose one session and pass its ID to exec.
$ ALPACON_OUTPUT=json alpacon work-session create --requester-type agent \
  --purpose "Restart rsyslog after rotating logs" --scope command,sudo \
  --sudo "systemctl restart rsyslog" --server <server> --expires-in 1h
# Or, for a read-only check
$ ALPACON_OUTPUT=json alpacon work-session create --requester-type agent \
  --purpose "Check application health" --scope command --server <server> --expires-in 1h
$ alpacon event wait --type work_session --target <SESSION_ID> \
    --until activated,resumed --fail-fast --timeout 10m
$ alpacon exec --work-session <SESSION_ID> <server> "uptime"
```

CI/CD and API automation use service tokens with endpoint-specific authorization for `exec`, `cp`, `edit`, and `websh <server> "<command>"`:

```bash
$ alpacon login <URL> -t <TOKEN_KEY>
$ alpacon exec <server> "..."
```

For browser login and personal API tokens, the CLI recommends an active, approved work session before command execution or REST file-transfer creation. Personal-token enforcement depends on the server version; the server decides admission.

A token cannot open an interactive `websh` terminal, run `websh watch`, `websh join`, or `websh invite`, or open a `tunnel`; those need `alpacon login` without `-t` (on a machine without a browser, open the printed URL on another device).

See `alpacon work-session --help` for session lifecycle, gating, and error codes.

## Login

```bash
$ alpacon login                                  # browser OAuth (default)
$ alpacon login --workspace my-ws --region us1   # cloud workspace by name/region
$ alpacon login alpacon.example.com              # self-hosted
$ alpacon login <URL> -t <TOKEN_KEY>             # API token
$ alpacon login myws.us1.alpacon.io              # cloud direct URL (deprecated)
$ alpacon login --workspace my-ws --region us1 -t <TOKEN_KEY> # CI / automation
$ alpacon login --workspace my-ws --region us1 --no-browser   # manual login from a headless shell
$ alpacon logout
```

Successful login writes `~/.alpacon/config.json` containing the workspace target and credentials. The file is kept `0600` and its directory `0700`; anything found wider is narrowed on the next command that reads it, and a mode that cannot be changed—a read-only mount, a directory another account owns—is reported on stderr once rather than treated as fatal. A `config.json` owned by an account other than the one running the command is refused outright instead of narrowed, because it names the host the CLI talks to and whether that host's certificate is checked. Two ordinary setups arrive at that refusal without anything being wrong: `sudo` that keeps `HOME` reads your file as root, and a container given `-v ~/.alpacon:/root/.alpacon` reads a host file owned by your uid. The error names both uids, so check them before acting on it—run the command as the account that owns the file, or bind-mount the directory for a container user with the same uid. Only when the two genuinely differ is the remedy to delete the file and log in again. Browser OAuth stores access/refresh tokens and access-token expiry; `-t` stores the supplied API token. In an interactive shell, re-login prompts with the stored target as the default instead of silently reusing it; non-interactive login requires an explicit host or `--workspace/--region`. `alpacon logout` deletes the local credentials even when the workspace is unreachable or the session has expired: the token blacklist, refresh token revoke and self-hosted logout request are best effort, and a failed one prints a warning that the server-side session may still be valid.

`alpacon login --insecure` skips TLS certificate verification for the workspace, for example one with a self-signed certificate, and for the storage that file transfers use. The choice is saved with the login, and `alpacon kube login` and `alpacon kube config` carry it into the kubeconfig they write. It never covers the sign-in service: browser login, access token renewal and the refresh token revoke at logout always verify its certificate. The workspace still names the sign-in service, so with `--insecure` someone who can change your connection to the workspace can name one of their own; use the flag only on a network you trust. If the certificate check fails behind a TLS-inspecting proxy, or because the sign-in service has a private certificate, add the CA that issued the certificate to the system trust store.

Keeping one `config.json` in a dotfiles tree works: a symbolic link at `~/.alpacon/config.json` is followed for reads and for writes, so a token refresh replaces the file the link names rather than the link itself, and `alpacon logout` empties the tree instead of leaving the refresh token there. The link is never chmod'ed—that is what stops someone else's link from aiming a mode change at a file you do not own—and what it resolves to is held to the same two refusals as any other config file: it must be a regular file, and it must belong to the account running the command. A link is not a warning by itself either: what it resolves to is read for its mode, and the notice about permissions the CLI could not narrow appears only when that mode actually grants another account access.

Browser login also sends a device identifier to Auth0 so an MFA prompt can be bound to the installation that requested it. It is a random value generated once and reused by every workspace this installation logs in to. On its own it authenticates nothing—an attacker who knows it still has to sign in as you—but it is the value your MFA verification is bound to, and it names this installation to the identity provider on every login and token refresh, so treat it as identifying rather than harmless: keep it out of logs and bug reports. It is stored in `~/.alpacon/device_id` with owner-only permissions, and unlike the config file it fails closed: an identifier whose permissions cannot be narrowed, or that turns out to be a link, someone else's file, or anything but a regular file, is ignored with a warning and MFA falls back to a weaker network fingerprint—a separate file from `config.json`, so it survives `alpacon logout`: the identifier describes the machine, not the session, and regenerating it would invalidate MFA verifications already tied to it and prompt you again. Delete the file to reset it; the next login generates a new one. A filesystem that cannot represent Unix permissions reaches the same fallback when its own mode is wide: FAT and exFAT report a mode the CLI cannot change, which passes when it grants no other account access—macOS reports `0700` there—and is refused when it grants group or other access, as a Linux `vfat` mount does under the default `fmask`. Mounting with `fmask=0077` is what turns that back into a usable identifier.

An installation that logged in before this identifier existed holds a refresh token issued without it. If the identity provider refuses to refresh that token with the identifier attached, the CLI retries the refresh without it, so the session keeps working and MFA verification falls back to the previous behaviour until the next `alpacon login`. Set `ALPACON_DEBUG=1` to see when that retry happens.

For Auth0 and MFA authentication the CLI opens the auth URL in your default browser; this is skipped automatically in SSH sessions and headless environments. To force it off, use `--no-browser` or set `ALPACON_NO_BROWSER=1`. The same env var also suppresses MFA browser prompts triggered by other commands.

If Auth0 refuses browser sign-in during `alpacon login` or `alpacon acl`, the CLI tells you when to use your original sign-in method or verify your email address. If you've been signed out or you signed out other devices, sign in again in your browser. Then rerun the original command. An `alpacon acl` command requests its own authorization for the command pre-approval ledger. The CLI omits Auth0's raw error description from device authorization failures.

If Auth0 couldn't send the verification email, wait a moment and rerun the original command.

## Shell completion

The Homebrew formula and the deb and rpm packages install completion for bash, zsh, and fish, so you do not run `alpacon completion` yourself. Your shell still has to load it: bash needs the bash-completion package, zsh needs `compinit` in your `~/.zshrc`, and a Homebrew install needs your shell set up as [Homebrew's shell completion guide](https://docs.brew.sh/Shell-Completion) describes. For any other install, or for PowerShell, load the script yourself:

```bash
source <(alpacon completion bash)                                  # bash (needs the bash-completion package; add to ~/.bashrc)
source <(alpacon completion zsh)                                   # zsh (add to ~/.zshrc after compinit)
mkdir -p ~/.config/fish/completions && alpacon completion fish > ~/.config/fish/completions/alpacon.fish  # fish
alpacon completion powershell | Out-String | Invoke-Expression     # PowerShell (add to $PROFILE)
```

## Commands

Run `alpacon --help` for the full command list. Common workflows below.

### Direct API requests

`alpacon api` sends one authenticated request to the current workspace's API. ENDPOINT is a path on that workspace, with or without a leading slash. The response body goes to stdout; an HTTP error also prints `HTTP <code>` to stderr and exits 1. Under `--output json`, an error envelope replaces that stderr line, carrying the HTTP status in `http_status` and the body's `code` in `error_code` when it has one, or `http_<status>` otherwise; the body stays on stdout and the exit code stays `1`. An MFA-required response opens the workspace MFA link and retries the request once MFA completes, like other commands—unless the request carries its own `-H 'Authorization: ...'` header, which is sent through unchanged.

When a write returns HTTP 202 with `status: pending_approval`, `alpacon api` exits `4`. It keeps the server's response on stdout and prints the approval notice on stderr, even with `--output json`. The usual `--include` and `--silent` rules still apply. If you expand an API token's scopes, only the scope change waits for approval. Other fields in the same request can already be saved.

An invalid endpoint, method, field, header, or input file exits `2`, and so does an unknown flag.

```bash
$ alpacon api /api/iam/users/-/
$ alpacon api -i /api/iam/users/                 # include status and response headers
$ alpacon api -F name=my-server /api/servers/servers/  # typed fields imply POST
$ alpacon api -X GET -f search=admin /api/iam/users/
$ alpacon api -X PATCH --input update.json /api/servers/servers/123/
```

Use `-f key=value` for strings, `-F key=value` for booleans, 64-bit integers, `null`, or `@file` contents. Repeated bracket keys such as `-f 'tags[]=one' -f 'tags[]=two'` build arrays; nested keys such as `-f 'filter[name]=demo'` build objects, keeping the full nested path in the query string too. With `--input`, `-f`/`-F` fields go to the query string and the file is the body. POST/PUT/PATCH default to `Content-Type: application/json` even with `--input`; `-H 'Content-Type: ...'` overrides it for a non-JSON body. `--input -` reads stdin, `-H 'Name: value'` sets a request header, `--silent` suppresses the body, and `--verbose` prints request and response headers to stderr with `Authorization`, `Proxy-Authorization`, `Cookie`, and `Set-Cookie` redacted (the same redaction applies to `-i/--include`). A response body written to a terminal is stripped of escape sequences and other control characters, tabs excepted so a TSV or column-aligned body keeps its layout; piped or redirected output is left byte-for-byte. `Host`, `Transfer-Encoding`, `Trailer`, and `Content-Length` overrides are rejected before sending the request—net/http sets `Content-Length` from the body. ENDPOINT must resolve to a path on the current workspace—an absolute URL, a network-path reference (`//host/...`), or any other host is refused; a URL appearing inside a query value, such as a callback parameter, is not rejected.

### Servers
```bash
$ alpacon server ls
$ alpacon server ls --tag env=prod --tag team
$ alpacon server ls --tag cloud:region=us-east-1
$ alpacon server describe <server>
$ alpacon server tag set my-server team=ops
$ alpacon server tag delete my-server team
$ alpacon server token tag set my-token cloud:region=us-east-1
$ alpacon server token tag delete my-token cloud:region
$ alpacon server create                          # interactive: prompts for name,
                                                 # platform (debian/rhel/suse/darwin/windows; suse is token-install only),
                                                 # and authorized groups
$ alpacon server rm <server>
```

`server ls` accepts no positional arguments. Use `--tag KEY` to find servers that have a tag or `--tag KEY=VALUE` to match its value. Repeat the flag to require **all** conditions. Values cannot contain commas because the API uses commas to separate filters.

Keys containing a colon need a nonempty value. On servers that support filtering by keys containing a colon, `--tag cloud:region=us-east-1` matches either `cloud:region=us-east-1` or `cloud=region:us-east-1`. Older servers split the filter at the first colon and match only `cloud=region:us-east-1`.

The `TAGS` column shows up to two `key=value` pairs, sorted by key with `cloud:` keys last. A dash means no tags, `…` marks shortened text, and `+N` counts the remaining tags. The JSON list omits tags. Use `alpacon server describe my-server` for the complete `tags` object in either output format.

#### Edit one tag

Use `tag set` with `KEY=VALUE` to add or change a tag. Use `KEY=` for an empty value. To remove the key, use `tag delete` (alias `rm`) with the key alone. For a registration token, give its unique name. Its tags apply to servers registered with it from then on.

Each command reads the current value and asks the server to change only that key. Success prints the full resulting `{"tags":{...}}` response. If someone changes the same key between the read and the write, the command exits 1. Check the current tags before retrying. With `--output json`, the error on stderr includes `server.current` when the server returns it.

Registered policy tags require policy authority in the web console. The CLI shows the server's refusal and any guidance it provides. If an older server lacks the tag edit route, the command exits 1 without trying to replace all tags.

When you edit other fields with `alpacon server update`, the CLI leaves unchanged tags out of the request so it preserves concurrent tag edits. Editing the tags themselves still replaces the whole map.

### Metric history

Read CPU, memory, disk and network measurements for one server or a fleet. The command needs a server that returns metrics history for several servers. With older servers, the CLI explains that this feature requires metric history for multiple servers.

Scoped tokens need both `server:read` and `metric:read`. The command reports when the workspace plan excludes Metrics or the workspace has disabled it.

```bash
$ alpacon metric cpu --tag env=prod --tag team --start 2026-12-19T00:00:00Z --end 2026-12-20T00:00:00Z
$ alpacon metric memory --group my-group --resolution daily --start 2026-12-01T00:00:00Z --end 2026-12-20T00:00:00Z --output json
$ alpacon metric disk-usage --server my-server --device /dev/sda1 --start 2026-12-19T00:00:00Z --end 2026-12-20T00:00:00Z
$ alpacon metric disk-io --server my-server --device sda --start 2026-12-19T00:00:00Z --end 2026-12-20T00:00:00Z
$ alpacon metric traffic --server my-server --interface eth0 --resolution realtime --start "$(date -u +%Y-%m-%dT%H:00:00Z)"
```

Choose at least one filter. Repeat `--server` to include any listed server, `--group` to match any listed group, and `--tag` to require every tag. A server must match each kind of filter you supply. Use names or UUIDs for servers and groups. Both disk commands require `--device`. Traffic requires `--interface`.

Tag filters work like `alpacon server ls`. Use `--tag KEY` to check for a tag or `--tag KEY=VALUE` to match its value. Use one flag per tag and omit commas. A key with a colon needs a nonempty value. For example, `--tag cloud:region=us-east-1` matches either `cloud:region=us-east-1` or `cloud=region:us-east-1`. Writing `--tag env:prod` instead of `--tag env=prod` exits with code 2.

Use RFC 3339 timestamps with a time zone. The interval includes `--start` and excludes `--end` (default now). Hourly history (the default) allows up to 31 days and daily history up to 365 days. Realtime covers the last 12 hours and accepts exactly one `--server` without groups or tags. The server returns at most 10 servers per page for hourly and daily history and allows up to 8,000 points per page. Shorten the interval if the request exceeds a limit.

The CLI reads all pages in sequence using the first response's start and end. Progress goes to stderr. The table groups samples by server name and UUID and shows UTC timestamps and units. Disk I/O uses bytes per second, network traffic uses bits or packets per second, and capacity uses bytes. Check the effective window on stderr to see how retention and the current time constrain the interval. `No data` means the server matched but had no samples for this interval and device. An empty selection means no visible server matched.

With `--output json`, stdout holds one object. Each entry in `results` has a `server` and a `points` array, which can be empty. Each point carries `sampled_at` and the original `values` with their units. The CLI keeps the first response's `count`, `window`, `limits` and `retention_days`. The merged document has `current` and `last` set to 1 and `next` and `previous` set to null. Check the exit code before using the result.

### Kubernetes clusters
```bash
$ alpacon kube ls                                # aliases: k8s, clusters
$ alpacon kube describe <cluster>
$ alpacon kube ls --output json

# Log in to a cluster, then use kubectl as usual
$ alpacon kube login <cluster>                   # context alpacon-<cluster>, made current
$ alpacon kube login <cluster> --purpose "debug crashlooping api pods" --scope kube_read,kube_exec --duration 2h
$ alpacon kube login <cluster> --purpose "roll out api v2 manifest" --scope kube_read,kube_write --duration 1h
$ kubectl get pods -A

# Use a work session you already have, and a separate kubeconfig
$ alpacon kube login <cluster> --work-session <ID> --kubeconfig ~/.kube/alpacon
$ kubectl --kubeconfig ~/.kube/alpacon get pods -A

# Or write a context that holds the session token itself
$ alpacon kube config <cluster> --work-session <ID>

# Optional: send kubectl through a local proxy
$ alpacon kube login <cluster> --proxy-port 18443
$ alpacon kube proxy <cluster>                   # --port 18443 by default; Ctrl+C to stop

# Confirm MFA when the cluster refuses a write or delete for want of one
$ alpacon kube mfa

# See your kube sessions, and log out of a cluster
$ alpacon kube sessions                          # open sessions; --cluster <cluster>, --all
$ alpacon kube logout <cluster>                  # without <cluster>, the current context

# Delete a cluster whose agent has been uninstalled
$ alpacon kube delete <cluster>                  # alias: rm; -y skips the prompt
```

The `kube` group appears only on workspaces whose server reports Kubernetes support. The CLI records that answer at `alpacon login` and `alpacon workspace switch`; elsewhere `kube` is hidden from help, and calling it prints a notice and exits with `1`. If support was turned on after you logged in, run `alpacon login` again.

A kube session runs under a work session that targets the cluster, and the session's scopes say what kubectl may do:

- `kube_read` reads: get, list, watch and logs. Every cluster session holds it.
- `kube_write` adds create, update, patch and delete. Without it the cluster refuses those requests with 403.
- `kube_exec` adds exec, attach and port-forward into pods.

`kube_write` and `kube_exec` each bring `kube_read` along, so `--scope kube_write` is sent as `kube_read,kube_write`. Your role mappings on the cluster also limit a session, though RBAC bindings made outside Alpacon can grant it more where the workspace policy lets the session open with a warning (see below). An AI agent's session may hold `kube_write` but not `kube_exec`. `kube_read` was named `kube` before the server renamed it, and `--scope kube` now exits `2` with a message that names `kube_read`. A workspace whose server predates `kube_read` refuses it, and the CLI then says the server is older; until that server is updated, create the session in the Alpacon web console, log in with `alpacon login` without `-t` if you use an API token, and open the session with `kube login <cluster> --work-session <ID>`.

Opening a kube session needs an interactive login: a token from `alpacon login -t` cannot open one. When the workspace requires MFA for Kubernetes exec, opening a session whose work session has `kube_exec` asks for MFA once per MFA window: `kube login` and `kube config` print the link, wait up to 3 minutes for you to finish it, and then open the session. An account with no username yet is asked for one, which is then set and the session opened; a non-interactive run exits `1` with `error_code` `user_username_required` and names `alpacon username set <name>`.

`kube login` finds that work session or creates it. With `--work-session` it uses the session you name. Otherwise it reuses one of yours that fits: the one `ALPACON_WORK_SESSION` names, the one an earlier login to this cluster used, or another session for the cluster that is active or still pending, which it waits on. A session fits only when it holds every scope `--scope` names, so a read-only session is not reused for a login that asks for `kube_write`; a login that asks only to read, as an AI agent without `--scope` does, skips a session that holds `kube_write`. Once a session it created or found is active, it must still hold the scopes the login asked for, and a login that asks only to read refuses one that gained `kube_write`; otherwise the command exits `1` without opening a kube session and names the `kube login <cluster> --work-session <ID>` that uses the session as it is. The one exception is a session that lacks the `kube_write` the login asked for and otherwise holds exactly the scopes it asked for: the command opens it without writes, warns on stderr that writes were not granted and exits `0`, and `scopes` under `--output json` lists what the session holds. Only when none fits does it create one from `--purpose`, `--scope` (`kube_read`, `kube_read,kube_write`, `kube_read,kube_exec` or `kube_read,kube_write,kube_exec`) and `--duration`, prompting for any that is missing in an interactive shell; non-interactively they are required. Without `--scope`, an AI agent asks for `kube_read` alone; pass `--scope kube_read,kube_write` when the work changes resources. A pending session is waited on for `--wait-approval` (default 5m); if it is still pending then, the command exits `4` and names the `kube login <cluster> --work-session <ID>` to run once it is approved, and a refused one exits `6`. It never changes your active work session, so `exec`, `websh`, `cp` and `tunnel` keep theirs. The context it writes runs `alpacon kube credentials` for the token, so `alpacon` must be on the `PATH` kubectl sees, and a kubectl that restricts credential plugins must allow it. The token is kept in `~/.alpacon/kube/`, readable only by you, never in the kubeconfig. Each time kubectl runs it, `kube credentials` checks the session with the server: an extended work session moves the token's expiry, and a session that has ended exits `3` with the `kube login` to run. While the server cannot be reached, the saved token is used until it expires. Logging in to the same cluster again replaces the context and closes the kube session the previous login opened. `alpacon logout` deletes the saved tokens.

`kube config` writes the same context with the session's token in plain text instead, under `--work-session` or the session `ALPACON_WORK_SESSION` names; your active work session targets servers, so it is not used. Without a usable one it exits with `3` and lists what to run next. Keep that file private (`chmod 600`); the token stops working when the work session ends.

Both commands write to the file `kubectl config` itself writes (`--kubeconfig`, else the first existing file in `KUBECONFIG` or the last one listed when none exists, else `~/.kube/config`), keep the other entries in it, and rewrite the file in kubectl's layout.

A cluster can grant a session more than Alpacon does, through RBAC bindings made outside Alpacon, and the workspace policy decides what happens then. Under a policy that warns, the session opens and both commands print a warning on stderr that names how many cluster-wide and namespaced grants the cluster's check found ("at least" when the check did not finish); `--output json` carries the server's `rbac_drift_warning` as it came, or `null` for a session that opened without one. Under a policy that refuses, no session opens and the command exits `1` saying so, with `error_code` `cluster_rbac_drift` under `--output json`; a cluster admin has to remove those bindings first, and the cluster's agent logs an `external_grant` line for each one.

A workspace can also require a recent MFA for writes and deletes in kube sessions. Once your MFA is older than the workspace's MFA window, the cluster refuses such a request with 403 and the message kubectl prints names `alpacon kube mfa`. kubectl cannot ask for MFA itself, so run that command: it prints a link, opens it in your browser, waits up to 3 minutes for you to finish MFA there, and exits `0`; then retry the request, which goes through until the window passes again. It works the same for Helm, Lens and any other client. The MFA counts only for the CLI that ran it, and the cluster checks the CLI that opened the session, so run it on the machine and login that ran `kube login` or `kube config`. If the same refusal comes back after it exits `0`, the session was opened by another CLI or before your last `alpacon login`: run `alpacon kube login <cluster>` again. When your MFA is still fresh the server issues no link; the command confirms that with one completion check, says so and exits `0`. `--output json` prints `{"workspace": ..., "verified": true, "already_verified": ...}`. Unless stdin and stderr are both terminals, as when an AI agent or a script runs it or stderr is redirected, it prints the link and exits `9` immediately, without opening a browser or waiting: the link still works after the command exits, so hand it to the person who signs in and run `alpacon kube mfa` again once they are done, which then exits `0`. An interactive run whose 3 minutes pass first exits `9` the same way. Under `--output json` both carry `error_code` `mfa_required` and the link in `next_actions`, and a run that does not wait writes nothing else to stderr. A session the server cannot tie to a CLI cannot be confirmed this way; its refusal asks you to run `kube login` again instead.

An agent session writes only when it holds `kube_write`, and in a workspace that enforces approvals each of its writes still waits for a person's approval. When an agent session attempts a Kubernetes write or delete that requires approval, the cluster refuses it with 403 and the message names `alpacon approval describe <ID>`. The detail shows who requested the change, the work session and its purpose, the Kubernetes target and query, the request body when available, and the approval deadline under **Request expires at**. The JSON preview folds only strings in an object's `kubectl.kubernetes.io/last-applied-configuration` annotation that exceed 256 bytes as sent. A JSON Patch with any `copy` or `move` operation keeps every annotation value visible. It warns when a JSON object repeats a key: Kubernetes may apply only the last value, and a create, update or patch is rejected instead when the first `fieldValidation` value in the query, the one Kubernetes reads, is `Strict`. Whenever the body shown differs from the bytes sent—formatted JSON, removed control characters, CRLF line endings shown as LF—a line names `alpacon approval describe <ID> --body > FILE`, which saves the exact bytes. Run `alpacon approval ls --type kube_mutation` to find these requests. An approval allows one run of the exact request: after approval, run the same Kubernetes command again, once, before the time in **Grant expires at**. Changing the request content requires a new approval. Advisory workspaces skip this approval.

`kube sessions` lists the open kube sessions you can see, newest first; `--cluster` narrows them to one cluster and `--all` includes closed ones. On a cluster you manage it shows everyone's sessions, which is why each row names its user. A session shows as open until the server closes it, which can be a few minutes after its token has expired. The kind column says what each session was used for: `api` when it opened no exec, attach or port-forward stream, otherwise the kind of its newest stream (`exec`, `attach` or `port_forward`), or `unknown` when the server has not recorded that kind; `--output json` carries the same value as `kind`. A server that does not report streams yet shows every session as `api`. A session that opened with the RBAC warning above shows its grants in the external grants column, such as `2 cluster-wide, 1 namespaced`, with a `+` when the cluster's check did not finish, or `unknown` when its counts are unavailable; the column is empty for every other session, and `--output json` carries `rbac_drift_warning` as for `kube login`.

`kube logout` removes the `alpacon-<cluster>` context, cluster and user from every file kubectl reads (or the one `--kubeconfig` names), deletes the token saved for the cluster, then asks the server to close the kube session. Without `<cluster>` it logs out of the current context, and exits `2` if none is set or alpacon did not write it. Everything on your machine goes first, so it also works when you are logged out: a session the server cannot close only draws a warning, stays open until its work session ends, and the command exits `0`. When the answer to the close is lost or takes longer than 5 seconds, the session may have closed all the same: the warning says so and names `alpacon kube sessions --all`, which shows its status. A current-context that named the removed context is unset, and kubectl then uses the current-context of the next file in `KUBECONFIG`, if any, which the command tells you. The work session itself is not ended. While another alpacon command is using the cluster's saved session, such as a `kube login` waiting on approval, `kube logout` exits `1` and changes nothing. Like `kube credentials`, it stays available on a workspace without Kubernetes support, since it may be cleaning up a context from another workspace.

`kube delete` removes a cluster from the workspace; the server also removes its role mappings and ends its open kube sessions. It asks first unless `-y`/`--yes` is given, and a non-interactive run without it exits `2` with `error_code` `confirmation_required`. A workspace admin, or an owner or manager of a group the cluster belongs to, can delete a cluster; anyone else gets exit `1`. A cluster whose agent is connected cannot be deleted: the server refuses with `cluster_cannot_be_deleted` and the command exits `1`, saying to uninstall the agent from the cluster first, with kubectl pointed at that cluster, and delete again once `kube ls` shows it as not connected. An agent installed with Helm is removed with `helm uninstall alpamon-kube --namespace alpacon-system` by default; one installed from the static manifest is removed with `kubectl delete -f` and the file or URL it was applied from. Uninstalling leaves the agent's credentials Secret, `alpamon-kube-credentials`, in its namespace, and the agent reuses it rather than registering, so delete that Secret before registering the same cluster again. A registration Secret you created yourself also stays after the uninstall and is yours to delete. Deleting changes nothing on your machine: when a context or saved session for the cluster is left there, the command names `alpacon kube logout <cluster>`, unless that logout, which works by name, would also remove a login to a same-named cluster of another workspace, or may, as when two kubeconfig files name it with different servers, and `--output json` prints `{"cluster": ..., "id": ..., "local_context": ...}` with that command in `next_actions`.

`kube proxy` is optional. It listens on `127.0.0.1` and relays HTTP CONNECT only to the cluster's proxy host, without reading the traffic, so kubectl's TLS stays end to end. kubectl uses it only for a context written with `--proxy-port` set to the same port. It finds the context the way kubectl does, across every file in `KUBECONFIG` (or the one `--kubeconfig` names). One proxy runs per cluster and port.

### Websh (terminal in your shell)
```bash
$ alpacon websh <server>
$ alpacon websh root@<server>
$ alpacon websh -u admin -g developers <server>
$ alpacon websh --share <server>                 # share via temporary link
$ alpacon websh join "<SHARED_URL>" --password <PASSWORD>
```

`websh join` also takes the URL as `--url "<SHARED_URL>"`; give one form, not both. Always quote the URL: it holds `?` and `&`, which the shell would otherwise read itself.

For a terminal you opened yourself, if the connection drops for any reason other than the session ending—a restarted service, a network interruption—the terminal reconnects to the same session instead of closing, retrying up to five times with a growing delay; input typed while it is down is not delivered. A terminal joined through a shared link does not reconnect: rejoin with the link if it drops. A blocked AI agent's terminal does not reconnect either: it ends as soon as the server refuses any of its requests for that reason—a reconnect, a resize or a sudo check—and sends no more input (see [When a command is denied](#when-a-command-is-denied)).

### Remote command execution
```bash
$ alpacon exec <server> "<cmd>"
$ alpacon exec root@<server> "docker ps"
$ alpacon exec -u admin -g developers <server> "..."

# Pass a secret with --env="KEY": the value is read from your shell, so it stays off
# the alpacon command line. Read it in rather than typing it inline, so it stays out
# of shell history too.
$ printf 'PGPASSWORD: ' && read -rs PGPASSWORD && export PGPASSWORD
$ alpacon exec --env="PGPASSWORD" <server> -- psql -h localhost -U app -c 'SELECT 1'
```

Flags go before the server name; everything after is the remote command.

Once the server accepts a command, `exec` and Websh command mode print its ID to stderr as `Command ID: <id>` before that command's output, under `--output json` as well, so stdout carries only the remote command's output and `alpacon exec <server> cat file > out` stays byte for byte. A command run again after a sudo approval or an MFA step-up is a new command and gets its own line. In table mode each line comes right before its command's output; under `--output json` the output is written when the run ends, after every line, so stdout can hold the earlier attempt's output as well as the re-run's, and the last line names the last command submitted. Use the ID with `alpacon exec logs`, the API, or the console; `alpacon exec ls` shows it in its `ID` column. `--detach` prints the ID on stdout instead: `Job submitted: <id>`, or an object whose `job_id` field holds it under `--output json`. Under `--output json` a foreground command held for approval or purpose prints its status object on stdout (see [Exit codes](#exit-codes)). A `purpose_required` object names the command in `command_id`.

When a finished command line carried a script (a heredoc, a multi-line `bash -c`, a decoded payload) or was only an interpreter, an absolute script path and plain arguments, `exec` and Websh command mode also print a hint on stderr with the `alpacon exec --file` command to use next time. A script run by its path with `sudo`, interpreter options or other commands gets no hint, because `--file` would not run it the same way. A line read as only a syntax check, such as `bash -n x.sh`, gets none either, because `--file` always runs the script. `--upload` and `--from-server` need a work session with the `command` and `webftp` scopes.

If the CLI stops waiting while the command is still running, it exits `10`. The command may still finish. **Do not run it again.** In table mode, stderr tells you how to follow the original command. With `--output json`, the last line of stderr is a `command_still_running` error envelope. It carries the message, `context.command_id`, `context.command_status` and the follow-up command in `next_actions`. Stdout keeps only the remote output received so far. For example, run `alpacon exec logs --wait 550e8400-e29b-41d4-a716-446655440000`. To check once, omit `--wait`. A single check on a running command exits `0`.

If delivery is still pending, or pending again after the server took it back, when the execution wait ends, the CLI reports `client_timeout` and exits `1`. Check the original command with `alpacon exec logs JOB_ID`.

`ALPACON_EXEC_TIMEOUT` sets how long foreground `exec` and Websh command mode wait for a command to be delivered and, once it is, for its result. The default is `30m`. The wait for the result starts once, at the first status that shows the command delivered or running, and later running statuses do not renew it, so set a longer duration for a longer command. The setting limits only the CLI's wait. It never cancels the remote command. Use a positive duration such as `45m` or `1h`. The CLI ignores surrounding whitespace and treats a blank value as unset. If the CLI cannot parse the duration, it warns and uses `30m`. Zero or a negative duration exits `2` before a foreground submission or the first `exec logs --wait` request. Plain `--detach` and `exec logs` without `--wait` skip this check.

Never put a secret on the command line: the server refuses the recognizable forms before the command runs. Pass it with `--env="KEY"` as shown above. The same applies to `alpacon websh` when it runs a command. See [When a command is denied](#when-a-command-is-denied) for the exact forms the server rejects and the machine-readable refusal.

The server also refuses some environment variables, such as ones that can change which program runs (`command_dangerous_env`), and environments it cannot accept (`command_invalid_env`). When the server lists the refused variables, the CLI names them, and under `--output json` the error envelope's `server.refused_keys` holds the names. Values are never included.

#### Verified file execution
```bash
# Run /opt/deploy.sh on the server as a verified file. The content is read from
# the same path locally and sent byte-for-byte; script arguments go after --.
$ alpacon exec --file /opt/deploy.sh root@<server> -- --fast

# Read the content from another local copy, and pick the interpreter.
$ alpacon exec --file /opt/deploy.sh --file-from ./deploy.sh --interpreter /bin/sh <server>

# Run a script that exists only on the server; the CLI reads its content from there.
$ alpacon exec --file /opt/deploy.sh --from-server root@<server> -- --fast

# Write a local script to the server and run it as a verified file, in one step.
$ alpacon exec --upload --file /opt/deploy.sh --file-from ./deploy.sh root@<server> -- --fast

# Propose that an approval stay reusable for 30 days. The approver decides.
$ alpacon exec --file /opt/deploy.sh --reuse-days 30 root@<server> -- --fast
```

`--file` runs the verified file on the host, so it cannot target a program inside a container or pod directly. For code that runs inside one (`docker exec`, `kubectl exec`), put the container command and the whole program in one host script, so the reviewer reads the program instead of an opaque line, and run that script as a verified file. For example, `container-work.sh`:

```bash
#!/bin/bash
set -euo pipefail
kubectl exec -i POD -c CONTAINER -- python - "$1" <<'PY'
import sys
print("mode:", sys.argv[1])
PY
```

```bash
$ alpacon exec --upload --file /tmp/container-work.sh --file-from ./container-work.sh root@<server> -- --dry-run
```

Put the code that runs inside the container in the script itself, as a heredoc passed on stdin as above. A script that only calls `manage.py <command>` or decodes a base64 or compressed payload gains nothing, because the reviewer still cannot read what runs.

`--file` submits a script as structured data instead of a command line: the platform hashes the bytes the reviewer sees, and the agent verifies at execution time that the file it runs on the server matches those bytes. The file must already exist at that path on the target server, or `--upload` writes it there first, and the local copy the CLI reads must be byte-identical, or the agent refuses to run it. A script that already exists only on the server takes `--from-server` instead: the CLI reads the file from the server as the account and group the script runs as, through the same file transfer `alpacon cp` uses, and submits those bytes, so no local copy is needed. The requester still submits the content and the agent still hashes the file at execution, so the guarantee is the same; a file that cannot be read, is empty, or exceeds 64 KB is refused before anything is submitted. `--from-server` does not combine with `--upload` or `--file-from`. When the server holds an ordinary command line it reads as a script on the target, such as `bash /opt/deploy.sh`, the pending-approval message adds the `--file --from-server` form of it. When the command line named its interpreter by a bare name, such as `bash` rather than `/bin/bash`, that form carries an `--interpreter` placeholder to replace with the interpreter's absolute path on the server, which `command -v bash` prints there. The held command stays queued and runs if approved, and the CLI cannot cancel it, so cancel it in the Alpacon console (Commands) before submitting that form, or the script waits on two approval requests. The form is left out when the command carried `--env`, which doesn't work with verified file execution. When the server sends no such form but reports that the held line carries a script body (a multi-line program passed to an interpreter such as `python -c` or `bash -c`, a heredoc, or an encoded body decoded into an interpreter such as `base64 -d | bash`; a plain one-line pipeline such as `cat x.py | python3` does not count, and chaining commands with `&&` does not count by itself), the pending-approval message adds an `--upload --file` template instead: save the body to a local file and run it as a verified file, with the container command and the program in that one script for code that runs inside a container. It is a template to fill in, not the held command rewritten, and the same cancel-first note applies. An Alpacon server release that sends this signal is needed; against an older server the message is unchanged. With `--upload` the CLI reads the local script once, writes those bytes to the `--file` path on the server, and then submits the same bytes, so the file the reviewer sees is the file written on the server, and the agent still hashes it at execution and refuses a mismatch. The file is written as the account and group the script runs as (`-u` or `USER@`, `-g`, or the server's default account when neither is given). A new file takes that account's umask and any missing directories are created; the interpreter reads the file, so it needs no execute bit. With `--upload` the path must be clean, with no `.` or `..` and no repeated or trailing slash, so the file written is the file the agent opens. A file already at that path is refused unless `--overwrite` is given, and an overwritten file keeps its owner and mode. A failed write stops the run before anything is submitted; a successful write stays on the server even when the submission is then refused. The pending-approval re-run hint leaves out `--upload` and `--overwrite`, since the file is already on the server by then. Both the path and `--interpreter` (default `/bin/bash`) must be absolute; the content is limited to 64 KB; `--env` does not combine with `--file`. Script arguments are recorded with the command, shown to the reviewer, and repeated in the re-run hint, so a secret goes in a file or the environment the script reads at run time, never in an argument.

An approval applies to exactly those bytes, on that server, as that account, with those arguments. It does not mean "the file is safe": environment, libraries, the interpreter's version and anything the script fetches at run time are your responsibility, and only the first entrypoint is verified. Composition (pipes, redirection, `&&`) goes inside the script, where it is reviewed and hashed with it. A reviewer can mark an approval standing, and you can reuse that approval for unchanged runs until it expires; changing even one byte sends the script back for review. `--reuse-days N` proposes how long that standing approval should last, 1 to 366 days. A proposal is not a grant: the approver decides whether reuse is granted at all, and a workspace may set a ceiling lower than N, in which case the server refuses the request with `file_exec_reuse_exceeds_max` rather than shortening it—resubmit with a shorter duration or none. A grant always expires, after the proposed days or at the workspace ceiling (1 to 366 days, default 90). Without the flag the request carries no proposal; the approver may still grant reuse up to the ceiling. A deployment with AI review turned off refuses verified files, with guidance to run the script as an ordinary command instead. So does a target whose agent does not support verified file execution: an Alpamon older than 2.8.3, which updating to 2.8.3 or newer fixes, or a platform without verified file execution, such as Windows, which updating does not fix. In both cases the guidance is to run the script as an ordinary command with an interpreter the server has.

The server refuses a command line over its length limit. `exec` then exits `1` and names the `--upload --file` command to run instead; save the command to a local file and run that. `-u`, `-g`, `--work-session`, `--purpose`, `--detach`, `--wait` and `--wait-approval` carry over, and the suggested command adds `--interpreter /bin/sh`, the shell a command line runs in, since a file otherwise runs with `/bin/bash`. Nothing is written to the server until you run it, and what you upload stays on the host at the agent's default mode, even when the file submission is then refused, so keep credentials out of the script. `--env` does not carry over: set the variables inside the script. A verified file is capped at 64 KB and must be valid UTF-8, and a command that breaks either limit says so in the same message. Under `--output json` the error envelope keeps the server's `max_length` code and `http_status` 400, with the command in `next_actions`.

### File transfer
```bash
$ alpacon cp ./local.txt <server>:/home/user/
$ alpacon cp <server>:/home/user/file.txt .
$ alpacon cp -u admin -g developers <SOURCE> <DESTINATION>
$ alpacon edit <server>:/etc/nginx/nginx.conf    # open a remote file in your local editor
```

A download runs a command on the server and waits for it, so a zero or negative `ALPACON_EXEC_TIMEOUT` exits `2` before it starts. This applies to `cp` downloads, `edit` and `exec --from-server`, even with `--detach`. An unreadable duration produces a warning and the wait defaults to `30m`. If you don't set it, a download whose command the server reports as running keeps waiting past `30m`, since a large file can take hours. Set it to end the wait sooner. Uploads don't use this setting.

`<server>:<path>` denotes a remote target. A file `cp` downloads is created owner-only—`0600` before the umask, which can only narrow it further—since remote files routinely carry secrets. A local file that already exists keeps its current mode instead; for such a single-file download, a warning on stderr says so when that kept mode is group- or other-readable. Recursive downloads and downloads of two or more sources arrive as an archive whose entries carry no Unix mode, so each extracted file lands at `0666` before the umask whatever its mode was on the server, and each directory created along the way at `0777` before the umask. A local file the archive overwrites keeps its own mode there too, and no warning covers that path. Saving in `edit` overwrites the remote file; ownership and permissions may be reset by server policy. `edit` only opens existing remote files—it downloads first, so it won't create a new one. `--editor` is tokenized without a shell (the file path is appended as the last argument), so shell syntax such as pipes (`|`), redirections (`>>`), or `&&` won't work.

`cp` uploads a file or ZIP over 5 GiB (5,368,709,120 bytes) in parts. This needs an Alpacon server and an Alpamon agent that support it, and the server sets the largest size it accepts. The server can also ask for smaller files in parts. Without that support, `cp` sends nothing for a file over 5 GiB and says what to update; in a multi-source upload, that stops every file. `edit` and `exec --file` upload up to 5 GiB. If a local file has no known length, such as a pipe, the CLI measures it before contacting the server. If that file exceeds 5 GiB, the CLI stops the entire upload.

An upload in parts sends up to four parts at a time and retries only the part that failed. It keeps retrying a lost connection until nothing has got through for five minutes. If the local file changes during the upload, the upload stops. Ctrl+C cancels the unfinished upload on the server and exits `1`; a second Ctrl+C quits at once, and the server then discards the upload when its time limit ends. If the server accepted the upload just before, `cp` reports it as `pending` instead. Once `cp` is only waiting for the result, Ctrl+C ends `cp` at once without a result, and the transfer goes on. An interrupted upload can't be resumed: run `cp` again.

Before archiving a folder, `cp` checks that it holds at most 50 GiB and 1,000,000 files and folders. From 100 MiB on, it also checks that the temp directory has as much free space as the files take up. To use another disk, set `TMPDIR` (`TMP` on Windows).

For a single upload, the CLI sends the byte count and SHA-256 digest of the exact file, script or ZIP it uploads. It makes a temporary copy of a local file or builds the ZIP before requesting the upload. Allow enough temporary disk space for that copy. A file over 5 GiB is read in place instead, and each of its parts carries its own SHA-256 digest. On Windows, a process that is killed can leave the temporary copy behind. Multi-source uploads send a list of names and may remain unverified. The CLI supports storage paths on the workspace host. It rejects the workspace upload trigger as a storage destination on any host.

For downloads, `cp`, `edit` and `exec --file --from-server` wait for the transfer to succeed before fetching data. When the server offers short-lived links, the CLI requests a fresh link for each fetch attempt. If the server refuses a link, the download stops. If the file is still being prepared, the error includes the transfer ID so you can check its status. Older servers supply the URL when the download starts. While a transfer is pending, the CLI checks the command for an approval hold, rejection or failure. After approval, the execution timeout starts when the CLI sees the command delivered.

When the server marks a download as verified, the CLI checks the size and SHA-256 of the received bytes against whichever values the server supplies. It checks ZIP archives before extraction. A mismatch leaves existing files unchanged, stops `edit` before opening the editor and stops `exec --file --from-server` before submitting the script. The error includes the file ID. Run `alpacon cp` again with the same remote sources and a local destination to fetch a fresh copy. Downloads without verified values work as before.

Storage links can use HTTP or HTTPS. The CLI follows same-origin redirects and allows HTTP to upgrade to HTTPS on the same host at port 443 or the original explicit port. Redirects must preserve the request method and cannot include user credentials. The CLI sends no workspace authorization header, cookies or Referer to storage.

If your token lacks the scope to read download status, the CLI can still save a file after the download command succeeds. The transfer remains unconfirmed and `cp` exits with code 1. Check the destination before trying again.

Under `--output json`, `cp` prints one object on stdout per run, once the server has created and named a transfer, however many sources the run copies: `ok`, `direction` (`upload` or `download`), and `results`, one entry per source with `source`, `destination` (for a file upload, the full path the server resolved it to, so `~` becomes the home directory of the account the copy ran as; built from the destination as typed when the server reports no such path). A remote `source` or `destination` names the account the copy ran as where the path needs it: still relative to the home directory, `alice@my-server:~/app.log`, since the same path names another file for another account, or on a one-letter server, `alice@h:/var/log/app.log`, which Windows would otherwise read as drive H. That is the account the server reports, else the one the command named, and none when neither is known or the spelling would not read back as that remote path: an account holding `@` or `:`, or one starting like a local path, such as `.\alice`. Each entry also carries `file_id` (the sources of a multi-source download share one archive transfer, so their entries carry the same `file_id`), `status` (`completed`, `failed` or `pending`) and a `message` on a failed transfer. Results omit signed download URLs. When the server answers a multi-file upload with a different number of uploads than sources, `cp` cannot tell which upload holds which file, so it prints one entry per upload, each with an empty `source`. A transfer the server refused before creating it prints no object, only the error envelope on stderr. A multi-file upload in which some files fail prints every file's result in that one object, with `ok` set to `false`, and exits `1`:

```bash
$ alpacon cp --output json a.sh b.sh my-server:/opt/app/ 2>/dev/null; echo "exit $?"
{
  "ok": false,
  "direction": "upload",
  "results": [
    {
      "source": "a.sh",
      "destination": "my-server:/opt/app/a.sh",
      "file_id": "550e8400-e29b-41d4-a716-446655440000",
      "status": "completed"
    },
    {
      "source": "b.sh",
      "destination": "my-server:/opt/app/b.sh",
      "file_id": "3f1c9a2e-7b4d-4e8a-9c6f-0d2b5e8a1f47",
      "status": "failed",
      "message": "b.sh: No space left on device"
    }
  ]
}
exit 1
```

A transfer the server had not settled when `cp` stopped waiting, or whose status `cp` could not read, stays `pending`. It did not fail either and may still finish. A pending transfer alone makes `cp` exit `1`, since the copy was not confirmed: a CI step stops there instead of going on with an upload that may not have landed, or with a downloaded file the server has not recorded as complete. When another error ends the command, such as a WorkSession refusal, that error's exit code applies instead.

Check the status before running `cp` again. The error on stderr lists one check per pending transfer, and with `--output json` both the stdout object and the stderr error carry them under `next_actions`. For a transfer ID that is a UUID, the check's `command` is the `alpacon api` call that reads its status; for any other ID, the check has no `command` and its `description` points to the Alpacon web console.

`alpacon cp` requires Alpacon Server 2.36.0 or later, both for Alpacon Cloud workspaces and self-hosted workspaces. Below that version, it fails on its first transfer-status poll instead of waiting for the transfer to finish. A path on a Windows server, such as `C:\Users\alice\report.txt`, is sent as `/C:/Users/alice/report.txt`, which needs Alpacon Server 2.51.0 or later.

### TCP tunneling
```bash
$ alpacon tunnel <server> -l 9000 -r 8082
$ alpacon tunnel prod-db -l 5432 -r 5432 -- psql -h 127.0.0.1 -p 5432 -U app appdb
$ alpacon tunnel prod-k8s -l 6443 -r 6443 -- kubectl --server=https://127.0.0.1:6443 get pods
```

`--` separates the tunnel command from the inner command. `alpacon tunnel` does not auto-detect app ports—pass `127.0.0.1:<LOCAL_PORT>` explicitly.

Under browser login with no usable work session, `tunnel` exits `3` (see [When a command is denied](#when-a-command-is-denied)). With `-- COMMAND`, once the tunnel is open the exit code is the inner command's own, so an inner command that exits `3` looks the same as a gate denial by exit code alone.

When one side of a forwarded connection finishes sending and half-closes it, as `nc` does when its input ends, the other direction keeps carrying data for up to five minutes. Past that, the tunnel resets the connection and says so on stderr. This needs Alpamon 2.8.7 or later on the server; with an older agent, the other direction still stops when the first side half-closes.

### Work sessions
```bash
$ alpacon work-session ls                          # my active sessions (default)
$ alpacon work-session ls --status all             # my sessions in any status
$ alpacon work-session ls --user all               # everyone's active sessions
$ alpacon work-session ls --user all --status all  # all sessions
$ alpacon work-session current
$ alpacon work-session use <session-id>          # set active session
$ alpacon work-session use --unset
$ alpacon work-session extend <session-id> --expires-in 2h --reason "customer escalation, still triaging"
$ alpacon work-session revoke <session-id>       # superuser
$ alpacon work-session cancel <session-id>       # requester withdraws own pending request
# Approving/rejecting a session happens in the Alpacon console (web), not the CLI.
```

Override the active session per command with `--work-session <id>` or `ALPACON_WORK_SESSION=<id>`. Resolution order: `--work-session` flag > env var > active session.

On servers that send `history_start`, `work-session timeline` reports when an open session's timeline omits entries older than the plan's viewing period. Table output gives the cutoff in local time on stderr. JSON adds `history_start` beside `timeline` and `recordings` as a UTC timestamp, or `null` when there is no cutoff or the server omits the field.

`work-session recording --index N` counts terminals in the returned timeline, so a saved index may now point to a different terminal. When there is a cutoff, successful runs report it in local time on stderr in both table and JSON modes and explain which terminal and recording history is outside the viewing period. Table mode also shows the notice if the list has no terminals or the index is out of range. JSON errors omit the notice so stderr carries the error envelope.

`complete` and `revoke` clear the active session when they end it. A session that ends anywhere else—it expires, an admin revokes it, or it is completed from the console—stays set until you run `alpacon work-session use --unset`; `ls` stops marking it as active and `current` warns that it has ended.

`create --cluster <name>` targets a Kubernetes cluster instead of servers: the session holds `kube_read` and optionally `kube_write` and `kube_exec` (see [Kubernetes clusters](#kubernetes-clusters) for what each allows) and nothing else, and takes no `--account` or `--sudo`. `kube_write` and `kube_exec` each bring `kube_read` along, here and in `work-session update --scope` on a cluster session. Open it with `alpacon kube login <cluster> --work-session <id>`. An agent session may hold `kube_write` but not `kube_exec`.

`create --account <name>` names the account the work runs as on the servers (for example `root`), so the approver sees it with the request. An agent session runs only as that account: a command that names no account runs as it, and one that names another with `-u` (for example `alpacon exec -u ubuntu web-01 -- uptime` on a session created with `--account root`) is refused with `work_session_account_not_approved`. A user session is not held to the account it declares, so a command runs as that account only when you name it with `-u`. The approver can change the account while approving.

#### Change information

Use `--kind`, `--reference` and `--recovery` on `work-session create` or `kube login` to tell the approver what you plan to do. Keep the purpose in `--purpose`. These optional details grant no access.

When `kube login` reuses a session, it leaves that session unchanged and warns if you supplied change information. For a pending session, the warning appears before the wait and shows how to send the details with `alpacon work-session update SESSION_ID` and the same flags.

```bash
$ alpacon work-session create --server web-01 --scope command --expires-in 1h \
    --purpose "Deploy the checkout service" --kind change --reference OPS-42 \
    --recovery "Restore the previous build"
$ alpacon work-session update <session-id> --reference OPS-43
$ alpacon work-session describe <session-id>
```

- Use `--kind read` to investigate, `--kind change` for planned work such as a deployment, or `--kind emergency-change` for an urgent fix.
- `--reference` takes a ticket or incident ID on one line, up to 128 characters.
- `--recovery` describes how to undo the change or restore service, up to 500 characters. An agent declaring `change` needs a recovery plan. An emergency change can proceed without one.

While approval is pending, `work-session update` sends only the fields you specify. Use `--reference ""` or `--recovery ""` to clear text. Changing the kind, ticket or recovery plan starts approval over. After approval, open a new session for different work.

The CLI prints a notice and the new approval request ID on stderr in table mode when the server reports a restart. JSON output carries `approval_restarted` when the server sends it, alongside `approval_request_id`.

`work-session describe` shows the stated details in the table and keeps `change_info` in JSON, where the emergency kind is `emergency_change`. If a response omits change information you sent, the CLI warns on stderr. When the server returns `change_info`, a detected agent that opens a session without `--kind` gets a reminder on stderr after the result, including in JSON mode.

#### AI agents

`alpacon commands` prints every visible command, flag and exit code as one JSON document, whatever `--output` says, so an agent learns the CLI in one call instead of walking `--help` page by page; `alpacon commands work-session` limits it to one group, and a path that names no visible command exits `2`. `exec` and `websh` read their own flags, so they carry `manual_flag_parsing: true` and list their flags in `long` or `example`.

The CLI detects when an AI coding agent runs it, from environment variables only, and names the agent on every request with the `X-Alpacon-Declared-Agent-Name` header (and `X-Alpacon-Declared-Agent-Version` when the environment states a version). The first match names the agent:

| Variable | Agent |
|---|---|
| `AI_AGENT=<name>` | the name given |
| `CLAUDE_CODE_CHILD_SESSION=1` | `claude-code` |
| `CODEX_CI=1`, `CODEX_THREAD_ID`, or `CODEX_SANDBOX` | `codex` |
| `GEMINI_CLI=1` | `gemini-cli` |
| `COPILOT_AGENT=1` or `COPILOT_CLI=1` | `github-copilot` |
| `CURSOR_AGENT=1` | `cursor` |
| `CLINE_ACTIVE=true` | `cline` |
| `GOOSE_TERMINAL=1` or `AGENT=goose` | `goose` |

Commands run through Claude Code's `!` prefix count as an agent too.

None of these count: no TTY, `CI`, `TERM_PROGRAM` or any other editor terminal, `CLAUDECODE` on its own, `REPL_ID`, `GOOSE_PROVIDER`, and `AGENT` with any value but `goose`. For an agent that sets none of the variables (for example Aider), set `AI_AGENT=<name>` in its environment.

If the task changes system files, packages or system services, or reads protected files or logs, open the session with `--scope command,sudo`. You can request the scope before you know the exact commands. If you know them, name them with `--sudo`. Adding sudo later usually asks a person a second time. If your account can do the whole task itself, such as editing its own files or restarting its own user service, `--scope command` is enough. Omit the leading sudo. Commas separate patterns, so skip `--sudo` for commands containing commas. Use wildcards only if the task requires them.

If you need sudo later, run `alpacon work-session update SESSION_ID --scope command,sudo` on the same session. Include every other scope you want to keep and add any known commands with `--sudo`. Wait for any required approval.

For discovery and session creation, set `ALPACON_OUTPUT=json` on each CLI invocation or in the agent's environment.

```bash
ALPACON_OUTPUT=json alpacon server ls
ALPACON_OUTPUT=json alpacon work-session create --requester-type agent \
  --purpose "Restart rsyslog after rotating logs" --scope command,sudo \
  --sudo "systemctl restart rsyslog" --server my-server --expires-in 1h
# Or, for a read-only check
ALPACON_OUTPUT=json alpacon work-session create --requester-type agent \
  --purpose "Check application health" --scope command --server my-server --expires-in 1h
```

On exit `0`, read `work_session_id` from the create result and pass it to `ALPACON_OUTPUT=json alpacon exec --work-session SESSION_ID my-server -- uptime`. On exit `4`, the session already exists: read its ID from `context.work_session_id` of the pending result, follow its `next_actions`, and wait for approval before running the command.

`admission_state` says who let a session in, that a rule rejected it, or what it waits for. `create`, `describe`, `current` and `ls` carry it in JSON on the session, and `create` puts it under `context` when it exits `4` or `6`. In table output, `create` says it in its messages and `describe` in the `Admission` row.

| `admission_state` | The session |
|---|---|
| `risk_band_pending` | waits for its AI risk rating; a rule may then open or reject it, and otherwise it goes to an approver |
| `approval_pending` | waits for an approver |
| `opened_by_rule` | was opened by a rule, without an approver |
| `approved_by_person` | was approved by a person |
| `rejected_by_rule` | was rejected by a rule once it was rated; `rejection_gate` names the gate and `next_step.kind` says what to do next |

The key is absent when the server does not settle the question: an older server, a session a person rejected, one that was cancelled (the server also cancels a pending session whose time runs out), or one a rule opened and a person later extended. It is also absent, with the rating, when the CLI cannot read one of the fields it comes from. The risk rating is `ai_suggestion.risk_level`, printed as `Risk rating` in table output and, when `create` exits `4` or `6`, in its message and under `context`. It shows once admission is decided, and never on a session a rule rejected. Until then `describe` and `current` also leave out of the server's JSON what else tells the rating: its explanation, each sudo policy's own rating and concerns, and the decision of a rule that matched on it. An older server's JSON is printed as sent.

When an agent is detected, `work-session create` opens an agent session. `--requester-type agent` opens one without naming an agent, and `--requester-type user` is refused with exit code `2` and a message naming every variable found—unset them, or run the command from your own terminal.

`extend` reads the session's `expires_at` back from the server rather than echoing the `--expires-in`/`--expires-at` value it sent, so the printed result is always what was actually applied.

`--reason` is required on every `extend`—a short justification an approver judges the request by. Whether the extension applies immediately or waits for approval follows the workspace's approval policy, the same rule `work-session create` uses: the CLI reports a queued extension pending (`status` `pending_approval` under `--output json`, with `requested_expires_at` and the request's own deadline in `context`; exit `4`) instead of the session already extended. Check `alpacon work-session describe <id>` for the request's status (`--output json` shows it under `pending_extension_request`), then run `extend` again with a new reason once the request is no longer pending—`extend` does not wait on its own. `error_code` `work_session_extension_reason_required` means `--reason` was missing or blank; `work_session_extension_already_pending` means a decision is already outstanding for this session (find its id with `alpacon work-session describe <id> --output json`)—wait for it before asking again.

### Identity (users, groups)
```bash
$ alpacon user ls
$ alpacon user describe <username>
$ alpacon user create / update
$ alpacon user delete <username> --archive-home
$ alpacon group ls
$ alpacon group member add --group <group> -u <user> --role <role>
$ alpacon group member rm --group <group> -u <user>
```

On self-hosted workspaces, `alpacon user create` prompts for a member's details. Create administrator and superuser accounts in the Alpacon web console. If Alpacon generates a password, the command prints it once as a plain line on stdout in either output format. If the member signs in with their company password, the command says so on stderr and leaves stdout empty. If the directory could not be checked, the command warns that the member may have a company password and still prints the generated password. If the server reports that the member was created but directory setup failed, the command leaves stdout empty and exits `1`. Make sure the member has a working account in your company directory, then have a superuser enable LDAP management for the existing member in the web console.

On supported servers and agents, `alpacon user delete <username>` keeps the home directory in place by default. Use `--archive-home` to request moving it to `/home/deleted_users/`, for example when someone else may reuse the username. Apps or services that rely on files in the home directory may stop working after the move. Use `-y` to skip confirmation.

Make two changes in the web console: deleting a user, and setting `is_active` to `true` in `alpacon user update`. The server refuses both with an API token and, where the workspace signs in through Auth0 as Alpacon Cloud does, from any CLI login. The command then exits 1 with `error_code` `auth_session_principal_required`, changes nothing and points to the console. On a self-hosted workspace without Auth0, both also work after you sign in to the CLI with a username and password. Setting `is_active` to `false` still works from the CLI.

### Workspace roles
RBAC roles are the single source of truth for what an account is and may do. Granting `admin` is what makes someone a workspace administrator, and granting `superuser` is what makes someone a platform operator—the `is_staff` and `is_superuser` fields on a user are read-only projections of those roles, so editing them in `alpacon user update` does nothing and the command says so.

```bash
$ alpacon user role ls <username>                   # roles a user holds, and at what scope
$ alpacon user role catalog                         # roles this workspace defines
$ alpacon user role describe <role>                 # what it grants, and who holds it
$ alpacon user role grant  <username> <role> --reason "<why>"
$ alpacon user role revoke <username> superuser --cascade
$ alpacon user role history <username>              # who changed what, and why
$ alpacon user role history --by-me                 # role changes you made
$ alpacon user permission ls <username>             # what those roles let them do
$ alpacon user permission can-i <username> server:update
```

With no arguments, `alpacon user role history` shows changes to your roles. Use `--by-me` to see changes you made, newest first. Add a username to limit the list to changes you made to that user's roles.

With `--by-me`, the Subject column shows who gained or lost a role, or which permission you added to or removed from a role. Each JSON entry includes `record_class`, `subject` and `permission_name`. A `role_binding` entry names the recipient in `subject` and leaves `permission_name` empty. A `role_definition` entry names the permission in `permission_name` and leaves `subject` empty.

The default is 25 entries. To save all your changes, set `--tail` high enough to cover them. This example saves up to 10,000 entries.

```bash
alpacon user role history --by-me --tail 10000 --output json > role-changes.json
```

`alpacon user role history` says how far you may read on a stderr line above the table, in the server's own word: `org` is the whole workspace within the plan's audit window, which takes the `role_audit_log:read` scope and the `admin` role bound to you directly on a paid plan; `bound` is, within the same window, the changes recorded while their subject was in a group you hold `auditor` on through a binding on that group itself (membership alone does not count)—holding `application:maintainer` directly on an Application also gives `bound`, but adds nothing to this per-user list, since those changes name the Application; `self` is only the changes that name you. Each of the three also includes the changes that name you. A value this build does not recognize is printed as sent, with a note that the list may not be complete. A change whose binding names an object you do not reach shows the object's kind and a hidden count under Target, and its reason as `(withheld)`; an erased row's reason shows as `(erased)`. Under `--output json` the command prints an object, `{"reach": ..., "entries": [...]}`, not a bare array: `reach` is the value the server sent (`null` when it sent none), each entry carries `target_type`, `target_id`, `targets_hidden` and `erased` beside `reason` as sent, so an empty `reason` can be told apart as withheld, erased, or never given, and `reach_changed` appears when the pages of a long read disagreed.

Granting `superuser` also creates a companion `admin` binding, so revoking `superuser` demotes to admin and leaves that companion in place; `--cascade` removes both. Changing a binding requires a workspace superuser and recent MFA.

An API token is refused on the `alpacon user role` commands, reads included, so they need a user login through `alpacon login`. Two carve-outs: `alpacon user role history` reads the audit log, which accepts a token carrying the `role_audit_log:read` scope—a personal token reads what its account reaches, and a service token is let in but reads nothing, so the command exits `1` saying so, with `error_code` `role_audit_reach_none` under `--output json`; and `alpacon user permission` is hosted on the IAM user endpoint, which accepts a token—except `can-i --explain`, which posts to the RBAC troubleshooter.

### API tokens
```bash
$ alpacon token create -n <name> --scopes "server:read" --expiration-in-days=7
$ alpacon token ls
$ alpacon token rm <token-id-or-name>
$ alpacon login <URL> -t <TOKEN_KEY>
```

Running commands and transferring files with a personal API token is being retired. Servers that carry this change issue no new personal token with the scopes that run a command or move a file, and refuse `*` and any wildcard that covers them; a token issued before keeps the scopes it holds, and the ACLs below still apply to it. Use service tokens for automation that runs commands or transfers files.

### Token ACLs
Each API token gets three independent **deny-by-default** ACL types—`command` (which shell commands the token can run via websh/exec), `server` (which servers it can reach), and `file` (which file paths it can read/write via cp). A bare token can do nothing until at least one ACL of each relevant type is granted; this is how `damage containment` is enforced on the token-auth path (`work session` plays the same role on the interactive-auth path).

```bash
$ alpacon token acl command add my-token --command="docker *"
$ alpacon token acl server  add my-token --servers web-01,web-02
$ alpacon token acl file    add my-token --path "/home/deploy/*" --action upload
$ alpacon token acl <type> ls     my-token
$ alpacon token acl <type> delete <acl-id>
```

On servers that manage command ACLs on the command pre-approval ledger, `alpacon token acl command add` and `delete` are refused with `command_acl_moved`; a Command ACL admin issues or revokes the entry with `alpacon acl entry` (below) or under Pre-approved commands on the service token's page in the web console, and a personal API token has no command list on the ledger. `alpacon token acl command ls` is unaffected, and servers without the ledger still accept these writes.

When the server refuses a command rule, `alpacon token acl command add` and `alpacon acl entry add` show its syntax hint beside the field path. For `--file`, `entries.0.command_pattern` identifies the first entry. Older servers show the field message.

In `alpacon token acl command ls` and `alpacon acl entry ls`, a number such as `[1]` before a command points to a syntax hint printed on stderr after the table. JSON keeps the original command and includes `syntax_hint` when the server sends it. A marked rule would fail today's save check and can still match a command. An unmarked rule gives no assurance that a command will run.

### Pre-approved commands
On workspaces that keep command ACLs on the command pre-approval ledger, `alpacon acl` manages the same entries the web console shows under Pre-approved commands: each one pre-approves a command pattern for a service token, run as one account, on chosen servers or on every server in the workspace. A personal API token has no command list on the ledger: `alpacon acl entry add` refuses one before sending anything, while entries an API token already holds can still be listed and revoked.

For a service token, omitting `--username` pins the entry to the application's own account. In `--username`, `''` or `*` matches any account bound to the application on that server; the application username matches only its own account. In `--groupname`, `''` or `*` sets no group restriction; the application username matches its own group. Any other value is refused. Lists also show entries that cannot apply to the token, marked `no` in the APPLIES column (`applies_to_token: false` in JSON).

```bash
$ alpacon acl entry ls [--token deploy-bot]
$ alpacon acl entry add --token deploy-bot --command "docker compose *" \
    --username deploy --server web-01,web-02 [--expires-at 2027-01-15T10:00:00Z]
$ alpacon acl entry add --file entries.json      # several entries, all or nothing
$ alpacon acl entry disable <entry-id>           # stop matching, keep the entry
$ alpacon acl entry enable  <entry-id>
$ alpacon acl entry rm <entry-id>...             # revoke

$ alpacon acl admin ls
$ alpacon acl admin grant 'auth0|65f0c1d2e3b4a5c6d7e8f901' --email alice@example.com
$ alpacon acl admin revoke alice@example.com
```

Only a Command ACL admin of the workspace may use these commands, and only with a browser login: the ledger is kept by the command signer, which accepts a person's own sign-in and no API token. The first `alpacon acl` command asks you to authorize the signer in the browser, the same way `alpacon login` does. That authorization is stored in `~/.alpacon/config.json` for the workspace it was given for, is used only with the command signer and audience it was issued for, is not renewed in the background, and is asked for again when it expires; `alpacon logout` and a new `alpacon login` remove it. An entry added without `--server` covers every server in the workspace, and the signer warns about it. The signer refuses to revoke the last Command ACL admin. On a workspace that does not use the ledger, `alpacon acl` says so and exits 1. Set `ALPACON_AI_URL` (and, for a signer behind another Auth0 API, `ALPACON_AI_AUDIENCE`) to reach a self-hosted command signer; Alpacon Cloud workspaces need no configuration. The signer URL must be https (plain http is accepted only for a loopback host), and its certificate is verified even when the workspace login used `--insecure`.

### Agent (Alpamon) management
```bash
$ alpacon agent restart <server>
$ alpacon agent upgrade <server>
$ alpacon agent install-pam <server>             # install alpamon-pam through the agent
$ alpacon server refresh <server>                # re-collect system information
```

`agent restart` and `agent upgrade` ask for confirmation first; pass `-y` to skip the prompt, which a non-interactive run (a script or CI job) needs. If the server has active user work—an open Websh/WebFTP session or an in-flight command—they are refused with exit code `5`; retry when idle, or pass `--force` to override. When the workspace asks for MFA, the CLI walks you through it and retries the request.

`agent install-pam` installs the `alpamon-pam` package on the server as root through the host's package manager, and leaves a server that already has the current version as is. It asks for confirmation and takes `-y` the same way, but it is not disruptive: active user work does not refuse it, and it has no `--force`. The server refuses it with `server_pam_install_unsupported` on a host with no `alpamon-pam` package (macOS, Windows, or an unknown package manager), with `server_pam_install_requires_sudo_with_mfa` while the workspace's "Use sudo with MFA" setting is off or the deployment cannot complete the MFA step-up (a self-hosted site without Auth0), and with `server_pam_install_in_progress` while an install is already pending on that server.

The CLI does not reboot, shut down, or upgrade the operating system of a server. Run those inside a work session instead, where sudo, MFA, policy or approval, and recording apply:

```bash
$ alpacon exec <server> -- sudo reboot
```

### Logs and audit
```bash
$ alpacon log <server> --tail=10
$ alpacon audit <filters>                        # workspace audit log
```

### More commands

Run `alpacon --help` for the full list, or `alpacon <command> --help` for details on any command.

Messages on stderr are colored only when stderr is a terminal. Set `NO_COLOR` to any non-empty value to turn color off.

## When a command is denied

When a command or file transfer receives a 403 gate refusal, or a submitted command is later rejected, the CLI prints a red banner on a color terminal, or the same plain-text box on redirected stderr, before its error. Plan, rate, token scope, role, MFA, authentication, and validation refusals do not produce denial signals:

```text
==== ALPACON: COMMAND DENIED ====
sudo on my-server as alice was refused by the risk gate and did not run. Session ses-1.
================================
```

Pending command, sudo, and Work Session approvals show an `ALPACON: APPROVAL PENDING` banner when the CLI starts waiting or reports pending. When the command detail's `approval_lane` is `assignee`, the held command is waiting for the confirmation of the work session's assignee—the person the agent acts for—not for an approver: the banner reads `ALPACON: CONFIRMATION PENDING`, says the confirmation is your own, and carries the console link where you confirm or reject it in the Alpacon web console. The messages `exec` and `exec logs` print name the assignee instead, since an agent may be the one reading them. Any other lane, or a server that sends no `approval_lane`, keeps the approval wording. The CLI never opens a browser for it. `--wait` and the exit codes are the same on both lanes. On the assignee lane the message and the console next action name the assignee as the one who decides, and that action carries the console link in `url` when the CLI trusts it; in a work session that is neither active nor paused, it only says to check the command and work session. A `session_paused` refusal, a command the pause closed (`denial_code: superseded_by_pause`), and the denial or hold that paused the session (`work_session_paused: true` on the command response, which keeps its own denied or pending outcome) show `ALPACON: SESSION PAUSED`. For a hold, the banner appears only while the response names the session `paused` or names no state, and in the second case it says the session may be paused; a marker beside an `active` or ended session is history, kept in JSON without a banner, and so does `alpacon work-session use` on a `paused` session. A denial alone does not mean the session paused. The CLI cannot resume a paused session; a person resumes or ends it in the Alpacon web console. With `--output json`, the banner goes to the controlling terminal (`/dev/tty` or `CONOUT$`) when available; stdout, stderr, and exit codes keep their existing contracts. Without a controlling terminal, the JSON run has no banner.

The CLI also attempts a desktop notification on macOS, Linux (`notify-send` when installed), and Windows. Its title is `Alpacon: command denied`, `Alpacon: approval pending`, `Alpacon: risk rating pending` (a Work Session no approver has been asked about yet), `Alpacon: confirmation pending` (a command held for the assignee's own confirmation, which shares the approval-pending rate limit), or `Alpacon: session paused`. The banner and notification include only the command's first word with its path removed, server, OS account, gate, and Work Session identifier when known; command arguments are omitted. The executable word is omitted if it contains quotes or backslashes. Account names must match `^[a-z_][a-z0-9_.-]{0,31}\$?$`; the server-returned username takes precedence over a command argument. Notification failures cannot change the result; each attempt has a two-second timeout, which the CLI waits for before exiting.

When the server supplies `console_url`, the link is included only if its origin is trusted for the current workspace. The banner body and the notification each stay within 256 characters: the message text is shortened to make room for the full link and its separator, keeping any `+N more.` count, and the link is omitted only when no message text would remain beside it. The banner shows the full link on its own line, and the Windows notification opens it when clicked. An untrusted link is omitted from both. A trusted link uses the workspace's scheme and either the same host and effective port, or, for a workspace under the default `alpacon.io` base domain, `alpacon.io` or one of its subdomains at the scheme's default port. Hostnames ignore case and a trailing dot; omitted HTTP and HTTPS ports mean 80 and 443. The URL must also be an absolute HTTP or HTTPS URL of at most 2,048 bytes, with no credentials, fragment marker, whitespace, control characters, or non-ASCII characters, and any explicit port must be between 1 and 65,535.

Desktop notifications are always attempted within the rate limit, including in CI and over SSH; when the desktop cannot show one, delivery fails silently. The only exception is Windows service session 0, reported by the OS. Text-mode banners still print: on the controlling terminal when stderr is a terminal, and on stderr otherwise, including when an agent runs with non-terminal stdio. JSON mode uses the controlling terminal independently of notification delivery. There is no local-signal opt-out. The banner prints for every event. Only the desktop notification is limited, to one per workspace, Work Session and kind every 60 seconds (workspace and kind alone without a session); repeats are folded into the next notification as `+N more.`, and the shared state is stored in `~/.alpacon/state/signals.json` across CLI invocations. A limiter step that does not finish within 500 ms, or a state file that is not a regular file, emits the notification without updating the state.

A submitted command the server answers with `status: denied` did not run. The CLI reports it as a final refusal and exits `6`, the same as a rejected command. This holds for `exec`, `exec logs`, `cp` downloads, and the downloads `edit` and `exec --file --from-server` make. A denied download fetches no file or archive, and the CLI never submits a denied command again.

Under `--output json`, `error_code` is the server's `denial_code`, falling back to `rejection_cause`, then `not_approved`; `server.denial_code` and `server.result` keep the server's own values. Text shown in the terminal has control characters removed. A WorkSession refusal at submission time still exits `3`.

The CLI recommends an active, approved work session for browser login and personal API tokens before command execution or REST file-transfer creation. Personal-token enforcement depends on the server version. Interactive Websh and tunnels require browser login and an active work session; service tokens retain their endpoint-specific authorization. When the server requires a session, the CLI can offer to select one as described below. An unresolved refusal produces a diagnostic and exit code `3`.

With browser login, `exec`, `websh`, `cp`, `edit`, and `tunnel` offer to reuse a fitting session or create one when the server reports a missing, expired, unusable, wrong-scope, or wrong-server session. Both stdin and stderr must be terminals, output must be `table`, and no AI agent may be detected. The offer is skipped when `--work-session` or `ALPACON_WORK_SESSION` names a session, or when `ALPACON_NO_WORKSESSION_PROMPT` is non-empty. Scripts, JSON output, and token authentication keep the diagnostic and exit code `3`.

A new session requires a purpose and defaults to a duration of `1h`. An invalid duration is prompted again without losing the purpose. The CLI offers at most once per selection, waits up to five minutes for activation, saves the selected session for this workspace, and retries the refused submission once. Declining reuse proceeds to the create prompt. Sessions scheduled to start beyond the five-minute wait are skipped. File execution with `--upload` or `--from-server` requests both `command` and `webftp` scopes. Declining creation, EOF, Ctrl+C before a session is in use (outside the approval wait), a failed lookup or create, or a session that cannot be verified or saved, including when another terminal logged in meanwhile, keeps exit `3`. Ctrl+C while a session is being created may leave one behind, and the CLI says to check for it. An unfinished approval wait, including one stopped with Ctrl+C, exits `4`, a request that was not approved exits `6`, and a failed status check or a new session with an unusable ID exits `1`. Before waiting for approval, the CLI names `alpacon work-session use <ID>` and says how to resume afterwards: re-run the command, drop `--upload` when the script is already written, or upload the copy `edit` kept. The reuse prompt names the account a session declares, and the account requested with `-u` when it differs; when the session declares none and an account was requested, it explains that the approved account cannot be checked, and the success and resume guidance for a newly created session reminds you to pass that account again to the command that resumes the work. A reused session does not make the command run as the account it declares. When the command names no account with `-u` or `USER@`, the success and resume guidance tells you to pass `-u` with the declared account; when it names another account, the guidance says so. The approver can change the declared account, so the CLI says so before the wait, and the success guidance names the account the approved session declares. The prompt shows an account only in printable ASCII, and the guidance only when it also has no single quote, double quote, or backslash and does not start with `-`, so POSIX shells, PowerShell 7, and Windows PowerShell 5.1 all read it back as written; any other account is reported as one that cannot be shown, and the guidance still says to pass it with `-u`. The `edit` guidance also keeps the `-u` account and the `-g` group the edit used. The account goes inside the destination only when `cp` reads it back as written with no quoting, and is otherwise passed with `-u`; an account or group that cannot be shown is asked for again.

An unresolved command refusal reads:

```
Error: the command operation requires an active WorkSession on this authentication.

  auth          : Browser login (interactive)
  reason        : no WorkSession selected for this shell
  required scope: command
  target server : prod-1

Next:
  alpacon work-session ls --status active  # find an existing active session; AI agent: reuse it by prefixing the gated command with --work-session <ID>
  alpacon work-session use <ID>  # human: attach an existing session (rejects agent sessions)
  alpacon work-session create --scope command --server prod-1 --expires-in 1h --purpose "<intent>" --use  # none active? create a new one (human)
  alpacon work-session create --scope command --server prod-1 --expires-in 1h --purpose "<intent>" --requester-type agent  # none active? create a new one (AI agent; prefix the gated command with --work-session <ID>). If the task changes system files, packages or system services, or reads protected files or logs, open the session with --scope command,sudo. You can request the scope before you know the exact commands. If you know them, name them with --sudo. Adding sudo later usually asks a person a second time. If your account can do the whole task itself, such as editing its own files or restarting its own user service, --scope command is enough. Omit the leading sudo. Commas separate patterns, so skip --sudo for commands containing commas. For example, restart rsyslog after rotating logs with --scope command,sudo --sudo "systemctl restart rsyslog". Check application health with --scope command.

Note: Browser login and personal API tokens require an active, approved WorkSession. Service tokens use endpoint-specific authorization.
```

With `--output json`, the same refusal is a structured envelope on stderr—scripts and AI agents branch on `error_code` and exec each `next_actions[].command` directly (the human hint, when present, is a separate `description` field):

```json
{
  "ok": false,
  "exit_code": 3,
  "error_code": "work_session_required",
  "message": "the command operation requires an active WorkSession on this authentication.",
  "reason": "no WorkSession selected for this shell",
  "context": {
    "auth_method": "Browser login",
    "required_scope": "command",
    "target_servers": ["prod-1"],
    "current_worksession": null
  },
  "next_actions": [
    {"command": "alpacon work-session ls --status active", "description": "find an existing active session; AI agent: reuse it by prefixing the gated command with --work-session <ID>"},
    {"command": "alpacon work-session use <ID>", "description": "human: attach an existing session (rejects agent sessions)"},
    {"command": "alpacon work-session create --scope command --server prod-1 --expires-in 1h --purpose \"<intent>\" --use", "description": "none active? create a new one (human)"},
    {"command": "alpacon work-session create --scope command --server prod-1 --expires-in 1h --purpose \"<intent>\" --requester-type agent", "description": "none active? create a new one (AI agent; prefix the gated command with --work-session <ID>). If the task changes system files, packages or system services, or reads protected files or logs, open the session with --scope command,sudo. You can request the scope before you know the exact commands. If you know them, name them with --sudo. Adding sudo later usually asks a person a second time. If your account can do the whole task itself, such as editing its own files or restarting its own user service, --scope command is enough. Omit the leading sudo. Commas separate patterns, so skip --sudo for commands containing commas. For example, restart rsyslog after rotating logs with --scope command,sudo --sudo \"systemctl restart rsyslog\". Check application health with --scope command."}
  ]
}
```

Any other refused request (HTTP 402, 403, 405 or 429) is reported the same way. When the server names the class of control that refused (`gate`) and what was missing (`missing`), the error line names both, for example `permission denied by the role gate (HTTP 403, code: rbac_permission_required): missing role`. `next_actions` then lists the server's own hint first, then `alpacon api <path>` when the server gave a path where the request's state can be read, then `Retry after Ns` when it sent `Retry-After`. The `alpacon api` action only reads: it never requests an approval or a scope. A path that is not plain path segments is left out, so an agent can run the command as it stands. Under an API token login (`alpacon login -t`) the path is shown as text in the action's `description`, with no `command`, because the paths the server names may refuse token authentication.

When a person has blocked an AI agent, the server refuses the agent's requests with HTTP 403 and `error_code` `agent_blocked`, or `workspace_agents_blocked` when every AI agent in the workspace is blocked. Whatever the CLI was doing then ends with exit code `1`: it does not retry, reconnect, keep waiting for an approval or send anything else. A read still waiting for its answer ends too, while a change already sent is waited for, since only the answer tells whether it took effect. A command that had already finished when `exec` or `exec logs` got the refusal keeps its output, exit code and any error report; the refusal is a warning on stderr ahead of that report, so under `--output json` the error envelope is still the last line. A command still running is not waited on once any of its reads is refused this way. Any other command whose change or read had already gone through, and which was refused only at a follow-up its result does not depend on, such as closing an earlier session or looking up names to show, likewise keeps its result and exit code and adds the refusal as a warning on stderr. The error carries the server's hint: stop, and tell the person you are working for. Under `--output json` the error envelope's `server` holds `gate` (`block`), `missing` (`unblock`) and that hint. `alpacon api` prints the response body as the server sent it. When a command ended because its agent was blocked (`error_phase` `terminated` with `denial_code` `agent_blocked`), `exec` and `exec logs` keep its output and report `Command terminated because this AI agent was blocked. Stop and tell the person you are working for; do not retry.`

When the workspace says an earlier command must finish, the terminal keeps the server's hint and shows the reason and `alpacon exec logs JOB_ID` for the earlier command. The JSON error keeps `reason_class` and `next_step` under `server` and gives one `next_actions` entry with `command` and `argv`. Run `argv` directly in the same workspace to read the earlier command with your existing access. An explicit `--output json` carries over. An incomplete or unsupported step keeps the existing hint-based guidance. A refusal that names a next step ends MFA, username, and WorkSession recovery. If the CLI receives HTTP 429 while it is already retrying, it waits for the server's `Retry-After` within the loop's limits, even when the response names a step. If the first sudo verification receives a 429, the CLI waits up to 30 seconds and retries the verification once before reporting a repeated throttle. The error envelope keeps any `retry_after` if the CLI returns the refusal.

A command that is the next step of its work session's approved execution plan, sent while the previous step's command has not finished, is held: the server answers HTTP 409 with `decision` `held`, `reason_class` `execution_order` and a `wait_for_command` step, and creates no command. `exec` and Websh command mode do not report that as an error. They read the previous step's command for up to 60 seconds, report whether it finished (with its status and exit code), ended without running or is still running, and exit `11` each time. A denied, rejected or cancelled command never ran, so its `finished` is `false`, unless it was terminated while running; when the previous command failed or never ran, the message says to tell the user, not to send the held command. When the previous command is waiting for its purpose, the wait stops at once and names `alpacon exec purpose JOB_ID`. It also stops at once when that command is waiting for approval, which takes a person. With `--detach`, `exec` reads nothing: it exits `11` at once with only the previous command's ID and `finished` `false`. They never send the held command again; the caller decides what to send next. Under `--output json`, stdout carries `{"status":"plan_step_waiting", ...}` with `decision`, `reason_class`, `previous_command` (`id`, `status`, `finished`, `success`, `exit_code`) and `next_actions`. If the previous command cannot be read, the hold is reported like the refusal above, with exit code `1` and `alpacon exec logs JOB_ID`; if the read is refused because the AI agent was blocked, that refusal is the error reported. A 409 that carries no `reason_class` is not a hold and keeps its usual error.

What each refusal code means and what to do next:

| `error_code` | Meaning | Next |
|---|---|---|
| `work_session_required` | no session selected for this shell | `work-session create --use` or `work-session use <ID>` |
| `work_session_not_active` | session not active (pending, approved, completed, revoked, or cancelled) | if pending or approved, wait; otherwise create or reuse a session. If the ended session is the workspace's remembered active session, run `alpacon work-session use --unset` to stop using it |
| `work_session_expired` | session has expired; the server refuses to extend it | create a new session with `work-session create`. If it is the workspace's remembered active session, run `alpacon work-session use --unset` to stop using it |
| `work_session_scope_not_allowed` | operation not in session scopes | create a session with the right `--scope` |
| `work_session_server_not_allowed` | target server not in session | create a session with the right `--server` |
| `work_session_cluster_not_allowed` | target cluster not in session | `alpacon kube login <cluster>`, or create a session with the right `--cluster` |
| `work_session_assignee_mismatch` | session assigned to another principal | `work-session use <ID>` with your own session |
| `work_session_agent_session_required` | the CLI runs under an AI agent, and the session is a user session | For `websh watch` and `websh invite`, the person who opened the terminal can share it from the console or their own CLI. For other commands, create an agent session and pass its ID with `--work-session`. If you're not an AI agent, unset the variables the diagnostic names or run from your own terminal. |
| `work_session_not_usable` | session is no longer usable | `work-session create --use` |

`work-session` subcommand failures (`create`, `use`, `extend`, ...), `event wait` / `event watch` failures, the inline-credential refusal below, and any command's usage error (exit `2`) also emit a JSON error envelope under `--output json`, with `error_code` carrying the server code when available, and `exit_code` matching the process exit code—`1` for a failed request, `2` with `error_code` `usage_error` for a flag or argument the command rejected (`confirmation_required` for a missing `--yes`). These envelopes may share an `error_code` with the gate-denial envelopes above—distinguish a subcommand failure (`exit_code: 1` or `2`) from a gate denial (`exit_code: 3`) via `exit_code`, not `error_code` alone. Run `alpacon whoami` to check upfront whether a work session is required for your auth. The JSON fields `worksession_required_for_access` and its legacy alias `work_session_required` report this guidance for command execution and REST file-transfer creation: browser login and personal tokens need an active, approved session; service tokens retain their endpoint-specific authorization rules. This does not require a session for ordinary reads or Work Session requests, and the flag does not prove that the selected session is approved. Older CLI releases report the flag only for browser login, so a false value is not permission to execute without a session. The server decides admission; personal-token enforcement depends on its version.

Separately from the work session gate, `exec` (and `websh` when running a command) is refused before the command runs if the command line itself contains a credential—a `-p`/`--password` flag, a `KEY=VALUE` secret such as `PGPASSWORD=...`, or a `user:pass@host` connection string. Pass the secret with `--env="KEY"` instead: its value is read from your shell, so it never appears on the command line the server stores. A script run with `--file` gets the same refusal when the script contains the credential, but `--env` does not combine with `--file`: take the secret out of the script and have the script read it from a file or the environment on the host at run time. The refusal is permanent—a retry submits the same command line or script—so rewrite rather than retry.

Exit code is `1`, and under `--output json` the refusal is an error envelope on stderr with `error_code` `command_inline_credential`. Its `next_actions` shows the rewrite: for `exec` and `websh`, a `command` with `--env="SECRET_NAME"` in that command's syntax (`exec` takes the remote command after `--`, `websh` takes it as one quoted argument), where you replace `SECRET_NAME`, `db-server`, and `<command>` and keep the other flags of your run; for a `--file` run, a `description` only, telling you to rewrite the script to read the secret on the host. After `--upload`, `message` also says to replace or delete the copy left on the server. The rejected command line and the script are never included. When the server sends its own `hint`, or a `next_step` the CLI can run as a command, `next_actions` carries that in place of the CLI's rewrite.

A command with a script body on its command line—a heredoc, a multi-line `bash -c` or `perl -e` body, or a decoded payload piped into a shell or interpreter—can be refused after it is submitted, when the workspace approval policy blocks script bodies, because the server cannot verify a script it sees only inline. When it is refused, save the script to a file and run it as a verified file, on the same server and as the same account (`-u`/`-g`). `--file` runs the script with `/bin/bash`, so add `--interpreter ABSOLUTE_PATH` for a script in another language, such as a `perl -e` body:

```bash
# write a local copy to the server and run it in one step
alpacon exec --upload --file /path/to/script.sh --file-from ./script.sh my-server
# or run a copy already saved at that path on the server
alpacon exec --file /path/to/script.sh --from-server my-server
```

The refusal is final for that command line, so it exits `6`, and the message names the code `use_file_execution`; under `--output json` the error envelope carries it as `error_code`, with both commands in `next_actions`. `alpacon exec logs` reports the same refusal for a command submitted with `--detach`; when the command detail does not name the account the command ran as, the commands carry `-u ACCOUNT` (and `-g GROUP`) placeholders to fill in, because a command without `-u` runs as the server's default account. The refusal applies to one command on one server: if you ran the same script on several servers and only some of them refused it, resubmit it as a verified file on those servers only, because the others have already run it. A server that does not support verified file execution answers `file_exec_unsupported_agent`.

A rejected command also shows why the server refused it. `exec`, `websh` command mode and `exec logs` print `rejection_cause` (`command_acl_denied`, `risk_denied`, `approval_rejected`, `work_session_terminated`, `unsigned_file`, and the others the server defines) and `rejection_gate` (`command_acl`, `risk`, `approval`, `work_session`, or null for `account_bound_to_other_person` and the two signature causes), then one next step that never suggests submitting the same command again; a cause this CLI does not know yet falls back to its gate. The one exception is `approval_rule_changed`: a command held for the assignee's confirmation is closed when the rule that sent it there changed while it waited, nobody refused it, and the step says that sending it again applies the current rule. When an approver rejected it and wrote a reason, the step is that reason, quoted as the approver's words (`The approver wrote: "..."`); the server sends it only to the requester and the request's approvers, and an older server never sends it. `alpacon approval describe` shows the same reason as a `Rejection reason` row. Under `--output json` the envelope's `error_code` is the `rejection_cause` (`not_approved` when none was recorded), both fields ride under `server` when the server sent either (with `rejection_note` beside them when the approver wrote one), the step is in `next_actions`, and the exit code stays `6`, except for `signature_invalid`, which keeps exit `1`. `exec ls` shows the cause and gate in the `Status` column of a rejected row; under `--output json` its `status` keeps the values `true`, `false` and `null` and the two fields ride beside it as `rejection_cause` and `rejection_gate`. `work-session timeline` shows them in `Details`. A command that ran but whose `sudo` the host refused reads `sudo denied: <code>` in `Details` instead of its exit result, even when it exited `0`, and `--output json` carries the code as `sudo_refusal_reason`. A `sudo grant` row reads what became of that one sudo (`allowed`, `not allowed`, or the request status it waits on). Several sudos can wait on one request in turn, and the server gives one refusal code per request without saying whose wait it ended, so what became of the request is told once, on the row of the sudo that filed it when that sudo did not run: its decision and time (`request rejected at <time> (sudo_approval_rejected)`), then `kept for the next run` when the terminal waiting on an approval had closed, `then blocked (<code>)` when a check refused it before it ran, or `expired after approval`. A sudo that filed the request and ran adds when it was decided (`request approved at <time>`). A later sudo names the request it rode on (`used the approval of <time>` once it ran, `retried with the approval of <time>` while its MFA step waits or after it was refused); `--output json` carries the request's flow under `sudo` (`entry_kind`, `decision`, `request_entry`, `refusal_reason`, `requires_mfa` and the rest) when the server sends it. When a rejected or denied command has `rejection_cause: command_acl_denied` and the server sends both a `denial_code` and a reason in `result`, the CLI adds the reason to its stderr message. JSON output uses the denial code as `error_code` and includes the reason under `server.result`. For `command_rejected_by_parser`, the Command ACL refused the command because it could not read its shell syntax. Follow the rewrite when the CLI displays the full reason, or run the command as a script a rule allows by name. Older responses without a denial code keep their original output. A rejected command whose detail names no cause—a server that sends neither field, or a row from before the server recorded one—says the server did not record why. A file command the agent refused for its signature after delivery reads as rejected too, even though its status is `completed`; it still exits `1`, as a failed completed command does.

A `sudo` that needs an approval is denied at once and exits `4` with the request left open. If its command detail already reads `rejected`, `expired` or `used`, it exits `6` instead, with or without `--wait`. An `expired` one says whether the request was cancelled or replaced by a newer one, its work session ended or nobody decided in time, when the server sends `sudo_grant_reason`; `--output json` carries that key too. When the command detail names the approval that holds it (`held`), `exec` and `websh` command mode list it under the message: the approval request's ID, the deadline for deciding it, and `alpacon api <path>`, the command's own detail, where `sudo_grant_status` reads `authorized` once it is approved. Approval does not resume the denied command: re-run it then, or pass `--wait` on the first run to have `exec` re-run it for you. A later run of the same command shares the open request but never reports its `sudo_grant_status`, so adding `--wait` to it cannot see the approval. An approval given after the deadline cannot be used, so the re-run files a new request. When the deadline has passed, the CLI asks for a new request and omits the status-wait command. If an approved re-run is denied and the deadline has passed, the warning reports those facts without inferring when approval occurred. Under `--output json` the same lines are in `next_actions`, and `request_id` is the approval request's ID. The approval request is shown for reference only: reading it takes access the command itself does not. A path that is not plain path segments is left out, and a server that does not send `held` prints what it did before.

A command held for approval can run after approval and any required WorkSession resume. An ended WorkSession prevents the held command from running in that session. Check its result with `alpacon exec logs JOB_ID`, or wait for it with `alpacon exec logs --wait JOB_ID`: that reports the result as `exec logs` does if it arrives during the wait. `--timeout` (default 5m) sets the initial wait for dispatch, verification or approval. Once the command is delivered, `exec logs --wait` uses one `ALPACON_EXEC_TIMEOUT` window for the result. Rate limiting can extend either wait. It exits `6` when the server refuses to run the command before delivery, `3` when the WorkSession gate refuses a status read (the job stays in place), and `4` when the initial wait ends before delivery or when a held command's WorkSession has ended. If `--wait` or `--wait-approval` expires while the command is still held, or approved but not yet delivered, `exec` exits `4`, including when it falls back to polling. It exits `4` without waiting further once the held command's WorkSession has ended. If the wait ends while the approved command runs, the CLI exits `10` and prints how to follow it. When the server sends a hint with a held command, `exec`, `websh` command mode and `exec logs` show it. In table mode, each hint is printed once as a `Hint:` line on stderr. Under `--output json` without a wait, the hint is only in `server.hint` of the `pending_approval` object. With a wait, in either format, a `Hint:` line goes to stderr as soon as the hint arrives, and a JSON `pending_approval` object also carries it in `server.hint`.

Also separate from the work session gate: when you authenticate with an API token or a service token, the server checks the request against that token's ACL rules before anything runs. A request outside those rules is refused with exit code `1` and a message naming token access control. This is a permanent refusal, not a transient one: a retry submits the same request. List the rules with `alpacon token acl command ls TOKEN`, `alpacon token acl server ls TOKEN`, or `alpacon token acl file ls TOKEN`, and widen them with the matching `add` subcommand (see Token ACLs for servers with the command pre-approval ledger). Deny-by-default applies per ACL type—a token with no rule of a given type has no access of that kind at all.

## Output contract

Stdout carries data. Warnings and messages go to stderr, as does help when the effective format is JSON. Run `alpacon help output` for a summary.

If the CLI cannot write the complete result to stdout, for example because the disk is full, it reports the reason on stderr and exits 1. If the command already failed, it keeps its exit code and reports both problems. A reader such as `head` can close a pipe early without a diagnostic. If stdout contains incomplete JSON, read the last line of stderr. If the error says something was already created, changed or run, don't repeat the command. Use `alpacon server token ls` to find a new registration token, `alpacon work-session describe SESSION_ID` to check a new session, or `alpacon exec logs JOB_ID` to read a command's output without running it again.

1. An explicit `--output table` or `--output json` selects the format.
2. A nonempty `ALPACON_OUTPUT` selects the format when the flag is absent. Only literal lowercase `table` and `json` are accepted. An invalid value exits `2` and names the input that supplied it.
3. A detected agent defaults to JSON. Other callers keep the usual table mode, including CI jobs and pipelines with no output preference or agent marker.

Set `ALPACON_OUTPUT=json` on a CI step to choose JSON for its CLI calls. Detected agents using JSON get no color, spinners, progress, or local prompts. Missing interactive inputs produce exit `2` with the flag or argument to supply. Use `--output table` or `ALPACON_OUTPUT=table` to restore the human interface.

On Alpacon Cloud workspaces, `alpacon workspace usage` reads usage from the signed-in workspace. Both formats keep the billing period, service usage and limits, and any plan and credit information the server provides. With `--output json`, the result also includes the server's `summary` object or `null` when the plan has no cost estimate. If the server omits `summary`, the CLI omits it too. Table mode leaves out the summary and prints “There is no cost estimate for this plan.” once on stderr for a null summary. Both formats exit 0. A billing permission denial (403), a server without the route (404) or a temporarily unavailable estimate (503) exits 1.

A person must run `authority create`, `group create`, `user create`, and the editor-based `update` commands for authorities, groups, notes, servers, users, webhooks, and workspace access control, authentication, and preferences. This also applies to Command ACL operations when browser authorization is needed, and to CSR creation when the endpoint requires confirmation for plain HTTP. Browser login needs a person. Agents can use `login --token` or, on a workspace that supports password login, supply both `--username` and `--password`. An agent can supply `--editor` or set `ALPACON_EDITOR` for `edit` and `--force` when an oversized file would need confirmation.

`exec` and Websh command mode write `Command ID: <id>` to stderr once the server accepts a command, in either format, so a person and an agent both get the ID that `alpacon exec logs` takes while stdout keeps only the remote command's output. `--detach` reports the ID on stdout instead, and a `purpose_required` object carries it as `command_id`.

A request to the workspace API that changes state (POST, PATCH, PUT or DELETE, and the GET that starts a `cp` upload, whether `cp` or `alpacon api` sends it) whose response is lost—it was sent, then the connection dropped or the wait for the answer ran out before the whole response arrived—may already have taken effect on the server. The CLI does not resend it. Its error says so, and under `--output json` the error envelope carries `"outcome_unknown": true`; for an `exec` submission `next_actions` names `alpacon exec ls --server SERVER`, which shows whether the command reached the server. Check before running the command again, since a second run can execute it twice or file a second approval request; [Check a write whose outcome is unknown](#check-a-write-whose-outcome-is-unknown) says how for each kind of write. A request refused before it was sent, such as a refused connection, and a request the server answered in full or with a 4xx or 5xx status leave the key out, except that an `exec` submission accepted with a JSON response the CLI cannot parse carries it. A write the server redirected carries the key when the CLI does not follow the redirect, following it fails, or its target answers with an error, since none of these answers the write itself. A write an `alpacon acl` command sends to the command signer carries the key under the same rules. The transfer of a file's contents to storage during a `cp` upload is not a workspace API request and never carries the key: when it fails, the CLI stops before asking the server to take the file, so the failed run delivers nothing to the server. The upload that run created is listed in `context.created`, and running `cp` again starts a new one. A read the server redirects to that upload GET is not followed: the CLI reports the redirect instead of starting the upload.

These workspace requests are not covered yet: after a lost answer the CLI can send them again. None of them submits a command:

- The event session the CLI opens in the background to receive events, such as a command's output or a Websh sudo prompt. A second session only delivers events.
- The channel Websh opens again after its connection drops. A second channel is another connection to the same session; opening it never submits a command again.
- Password login on a self-hosted workspace (`alpacon login` with `--username` and `--password`). Running the login again only issues and stores another token.

Some commands warn on stderr when a write's outcome is unknown and keep their usual exit codes. When the CLI loses the answer to a work session it offers to create after a refusal, the command still ends with the original refusal and exit `3`. Check `alpacon work-session ls --status all` before creating another, since a session waiting for approval is not in the default list. `kube logout` reports a close it could not confirm as a warning and in `sessions[].close_error`, and exits `0` because the local cleanup is done. During `alpacon logout`, a lost response to the workspace logout or token blacklist request produces a warning on stderr. Local cleanup can still succeed with exit code `0` and no JSON error envelope. The server session may still be valid.

### Check a write whose outcome is unknown

A write whose answer was lost often leaves no ID, because the ID was in that answer. Do not run the command again yet. Read the current state first:

| Write | Check | It took effect when |
|---|---|---|
| `exec` or Websh command mode | `alpacon exec ls --server SERVER` | your command is listed with a matching time; read it with `alpacon exec logs JOB_ID` |
| `cp` upload, with an ID in `context.created` | `alpacon api /api/webftp/uploads/ID/status/` | the status reports that transfer's result |
| `cp` upload, with no ID | none needed | the file was not delivered, so run `cp` again. The server may have recorded an upload that never received its file |
| `work-session create` | `alpacon work-session ls --status all`, then `alpacon work-session describe SESSION_ID --output json` for each candidate | a single session matches this attempt's purpose (`description`), targets and creation time (`added_at`). Include sessions awaiting approval. If several sessions match, the outcome is still unknown |
| another create, such as `note create` | the group's `ls` | an entry with your values is listed that was not there before this attempt; an older one proves nothing |
| `work-session extend` | `alpacon work-session describe SESSION_ID --output json` | the session now has the requested expiry, or a new pending request matches the requested expiry, reason and submission time (`requested_expires_at`, `reason` and `added_at` in `pending_extension_request`); an older pending request proves nothing |
| `work-session update` | `alpacon work-session describe SESSION_ID --output json` | the requested values are present, or `pending_modification_request.changes` and `pending_modification_request.added_at` match this attempt. In the latter case, approval is still pending. Values that were already set before this attempt do not show that it landed, and `servers_hidden` or `clusters_hidden` gives only a count, so a change to hidden targets stays unknown |
| another update | the group's `describe`; for `acl entry enable` and `disable`, `alpacon acl entry ls`; for `workspace` settings, the command that prints them | the new value shows |
| delete | read the target by ID where possible, e.g. `alpacon note describe NOTE_ID`. Otherwise check the full list or, for `group member delete`, `alpacon group describe GROUP` | the read confirms the target is gone, or the complete list no longer includes it. Absence from a limited list is inconclusive |
| `kube login` while creating a WorkSession | the same two commands as `work-session create` | a single session matches this attempt's purpose, cluster and creation time, including one awaiting approval. If several sessions match, the outcome is still unknown |
| `kube login` while opening a kube session | `alpacon kube sessions --cluster CLUSTER` | you have an open session that was not there before this login; an older one proves nothing. The new session's token was only in the lost answer, so it cannot be used: run `kube login` again, which opens another |
| `kube logout`, or `kube login` closing the previous kube session | `alpacon kube sessions --all` in the session's workspace | the ID from the warning, or from `sessions[].id` of `kube logout`, has status `closed`. If the ID is missing, check with the account that opened the session or a cluster manager. Otherwise the outcome remains unknown |
| `agent restart` and other server actions | none proves it | treat it as done, and run it again only if the server still needs it |
| `alpacon api` | a GET that only reads the changed resource; never the `/api/webftp/uploads/ID/upload/` path, whose GET starts the upload again | the change shows |

An empty result from a limited list is inconclusive. For example, `exec ls` and `note ls` show the newest 25 entries by default. Use `--tail` to look further back. The server may still be working on the request, so check again after a short wait.

For a create, an older entry with the same values proves nothing. Some values are only in the lost answer, such as a token's secret or the password `user create` generates. Delete and replace a token only if you are sure this attempt created it. For an API token, compare the IDs in `alpacon token ls --output json` with a list saved before the request, rule out one that someone else created in the meantime, and delete it by ID. `alpacon server token ls` shows no ID, so a registration token can be told apart only by a name that was not in use before. If you cannot tell which token is new, leave existing tokens in place. For `user create`, confirm that this attempt created the account before setting a new password. An agent that cannot establish the outcome should stop and ask a person before taking further action, and should not repeat the write.

In agent mode, a standalone `tunnel` or `kube proxy` writes a single JSON readiness line to stderr with `status` set to `ready`, `local_address` containing the bound host and port, and `remote_address` containing the destination. For `tunnel --local 0`, use the port in `local_address`.

Some results are passed through to stdout in their original form, including in JSON mode.

| Command | What reaches stdout |
|---|---|
| `exec`, Websh command mode, `exec logs` | the remote command's output |
| interactive Websh, `websh join`, `websh watch` | the terminal session |
| `tunnel` | its local command's output |
| `edit` and other commands that open `$EDITOR` | the editor |
| `api` | the response body |
| `work-session recording` | the recording |
| `user create` | the generated password |
| `completion` | the script |

Some create commands still print human success messages or installation instructions. These include `token create`, `token duplicate`, `authority create`, `webhook create`, `csr create`, `group create`, `note create`, and `revoke create`. `server token create` returns the registration token response in JSON mode.

When `group create`, `group update`, `server update` or `server token create` returns exit code `4`, the group assignments are waiting for approval in the web console. A new group already exists, and other edits may already be saved. Check Approvals before you submit another change. The CLI shows the request ID and a trusted review link when available. With `--output json`, stdout includes `ok: false`, `status: pending_approval`, `exit_code: 4`, a message and `applied: false` for the assignments. Look for the ID in `context.request_id` and the link in `next_actions[].url`.

If writing the pending JSON to stdout fails, the command still exits `4`. Check stderr for the request ID and trusted review link when available. For a new registration token, stderr also gives its ID when available and suggests `alpacon server token ls`. It never repeats the key.

The same pending result and exit code apply to `group member add` and `token acl command add`, `token acl server add` (including `--servers`), `token acl file add` and the deprecated `token acl add` when the server returns HTTP 202 with `status: pending_approval`. The membership or ACL change has not taken effect.

A new registration token cannot register servers while approval is pending. If you receive its one-time key, save it now, even on exit `4`. In text mode the key appears on stderr. In JSON it is in `resource.key` while pending or `key` on immediate success. If the server creates the token immediately but returns no key, the CLI exits `1` even though the token exists. If the server omits the key, check `alpacon server token ls` before creating another token.

The installation guide from `server create` uses its own `--json` flag. With `--json`, a new token's key appears only in the JSON result. Scripts that read the key from stderr must read `token_key` (`token-install`) or `registration_token` (`ansible`) from stdout. If the guide request fails or you cancel it after the token was created, the error identifies the token by name and ID. Use `alpacon server token ls` to find it.

The plain guide shows a new key as soon as the token is created. Both formats include the key in the installation commands when possible. If a command still shows `<REGISTRATION_TOKEN>`, replace it with the key you saved when you created the token. A key that contains quotes, spaces or other characters that would break the command is left out of the commands and Ansible snippets. Escape it first: by your shell's rules in commands, and by the file's own rules, such as YAML, in Ansible files. Either reminder goes to stderr, including with `--json`.

In JSON mode a few outcomes print one object on stdout instead of a result or an error object:

| Exit | Object | When |
|---|---|---|
| `0` | `{"ok":true,"status":"running", ...}` | `exec logs` without `--wait` on a command that is still queued or running, unless the server reports it approved and not yet started (exit `4`) |
| `4` | `{"status":"pending_approval", ...}` | the action is waiting on a human approver or, once approved, on its start, `exec logs --wait` ended with the command still queued or being verified, or `alpacon event wait` ended with no deciding event |
| `7` | `{"status":"purpose_required", ...}` | the gate asks what the command is for |
| `8` | `{"update_available":true, ...}` | `alpacon update --check` found a newer release |
| `11` | `{"status":"plan_step_waiting", ...}` | `exec` was held behind the previous step of its execution plan; nothing was submitted |

Every other failure in JSON mode ends stderr with one single-line JSON object. A completed denial from `alpacon user permission can-i -q` exits quietly. A permission check that fails to run prints an envelope. Pressing Ctrl+C at a password prompt exits `1` and prints a `cli_error` envelope with the message `password entry cancelled` in JSON mode. The fields are `ok` (`false`), `exit_code` (the process exit code: of a remote status, the low 8 bits on Unix and the low 32 bits read unsigned on Windows, and never `0`), `error_code`, `message`, `context.operation`, and usually `command` (the command path with aliases resolved). Optional fields, only ever added: `http_status`, `retry_after` (seconds), `reason` (why a work session refused it), `server`, `next_actions` (`[{command, url, description, argv}]`; `url` is a page a person opens, such as the MFA link an AI agent gets for `auth_mfa_required`; when the server already holds MFA as complete, the action says to run the command again instead, without `--upload` once `exec --upload` wrote the script), `remote_exit_code` (the remote command's own status under `exec`, Websh command mode, and `exec logs`), `partial.count` (rows already on stdout), `context.work_session_id` (the work session the failed command created or waited on, which still exists), and, under `exec`, Websh command mode and `exec logs` when a sudo call was denied, `sudo_denial.category` (the newest denial a person can clear, one that filed an approval first) with `sudo_grant_status` and `held` exactly as the command detail sends them, `null` included: `pending_approval` means wait, `authorized` re-run once, `rejected` stop, `expired` ask whether to submit again, `used` or `null` ask the user, and `held: null` beside `pending_approval` means the request was cancelled. The two grant keys are left out when no denial filed an approval and each is `null` or missing, and a key the server did not send is left out rather than shown as `null`; any other value, such as `pending_mfa`, passes through. The `pending_approval` object `exec` prints for such a denial carries the same keys. When the command still exits `0`, stderr ends instead with one line carrying them, `{"ok":true,"exit_code":0,"context":{"operation":"command"},...}`.

`error_code` is the server's code when it sent one, otherwise the CLI's own: `usage_error`, `confirmation_required`, `not_logged_in`, `network_error`, `not_approved`, `mfa_required`, `cli_error`, `command_still_running`, `remote_command_failed`, `local_command_failed` (tunnel's command after `--`), `purpose_refused` (`alpacon exec purpose`, which earlier releases reported as a status object on stdout), or `http_<status>`. See [Exit codes](#exit-codes).

## Exit codes

| Code | Meaning |
|------|---------|
| `0`  | Success, or nothing has failed yet: `exec logs` without `--wait` on a command that is still queued or running exits `0` with a `running` object under `--output json` (see "Output contract"), unless the server reports it approved and not yet started, which exits `4` |
| `1`  | General error (network failure, server error, etc.), and permanent refusals such as a credential on the command line (`command_inline_credential`) or a blocked AI agent (`agent_blocked`, `workspace_agents_blocked`)—see "When a command is denied". Also: `alpacon user update` when the edit touched `is_staff` or `is_superuser`, which are read-only and are never sent (any other field in the same edit is still applied); and a negative answer from `alpacon user permission can-i -q`, which is indistinguishable from a failed check by exit code alone—drop `-q` and read the `allowed` field of `--output json` when a script has to tell them apart. Also: a list cut short by a failed read—see "Partial list output" below. Also: `alpacon user role history` when the server answers `reach: none`, as it does a service token, since the empty list it sends says nothing about the user (`error_code` `role_audit_reach_none`). Also: an ID in a server response that is not a single path segment ("the server returned an unusable ... ID"), since the command line was valid. Also: `work-session create` when it fails after the session exists—a `--wait` status check that fails for a reason a retry would not fix, such as an answer that names another session, or a `--use` that cannot set the session active—and `kube login` or a command that offered to create a work session when its status check fails that way; the CLI names `alpacon work-session describe <id>` rather than another create, and under `--output json` the envelope carries it in `next_actions` and as `work_session_id` in its `context` |
| `2`  | Usage error (`utils.ExitCodeUsageError`). Check the arguments, flags and any zero or negative `ALPACON_EXEC_TIMEOUT` set for a command wait or download. Covers a flag or argument Cobra rejects while parsing (an unknown flag or subcommand, a bad flag value, a wrong argument count, a missing required flag, flags that exclude each other), one a command's own check rejects (an invalid `--output`, a group run without a subcommand, a value a command validates, an ID that is not a single path segment, a name that is blank), `alpacon api`'s own input validation, and the positive-value check behind `--tail`, `--limit`, and `--valid-days`. In a non-interactive run these prompts check for a terminal first and exit `2`: the confirmation `--yes` skips, `server create`'s `--platform` and `--token`, `user invite`'s email, `login`'s HOST, `work-session create`'s `--purpose`, `--scope`, `--server`, and `--expires-in`/`--expires-at`, `work-session extend`'s expiry, `kube login`'s `--purpose`, `--scope`, and `--duration` when it creates a WorkSession, `revoke create`'s `--certificate` and `--reason`, and `edit`'s confirmation for a file over 10 MB (`--force`); any other prompt reads stdin and exits `1` on no input, even where a flag would have answered it. Under `--output json` every usage error emits one error envelope on stderr with `error_code` `usage_error`, except a missing `--yes`, whose `error_code` is `confirmation_required`; a group run without a subcommand also prints its help on stderr before the envelope. That holds for a parse error too, from Cobra or from the flag parsers of `websh` and `exec`, even one that stopped before reading `--output json`: the CLI looks for `--output` before any `--`, while `websh` and `exec` use an `--output` only when their parser read it before the refusal, since the words after the server are the remote command. In table mode a parse error prints the error and a `Run '<command> --help' for usage.` line. A command line that parsed and passed the command's own checks exits `1` when anything else goes wrong: an environment a flag cannot fix (not logged in, a self-hosted or Alpacon Cloud mismatch, a missing permission, a prompt no flag or argument can answer), a name the server does not know, and a server refusal, even one that rewriting the command would fix, such as `command_inline_credential` |
| `3`  | WorkSession gate denied—the active session does not authorize this action. Also returned by `kube credentials`, which kubectl runs, when no kube session is saved for the cluster or the saved one has ended: run `alpacon kube login <cluster>` again. It exits `3` as well when the server refuses to check the session; the message then names the refusal, and says to run `alpacon login` first when the login itself was rejected. For a blocked AI agent it exits `1` instead, with the server's hint alone |
| `4`  | Pending human approval—group assignments and other writes awaiting review in the web console (see [Output contract](#output-contract)), or the action is awaiting an out-of-band approve/reject in the Alpacon console (web/Slack), or, for `exec logs --wait`, is still queued or being verified before any approval exists; it is not refused. A held `exec` or `websh` command runs after approval and any required WorkSession resume, and never runs in a WorkSession that has ended, so check it with `alpacon exec logs JOB_ID`; running the command again, with `--wait` or without, would submit it a second time. For sudo denied pending approval, re-run it after approval. Pass `--wait` on the first `exec` run to block (`--wait-approval DURATION` sets the wait, default 5m); to block on a command that is already held, run `alpacon exec logs --wait JOB_ID`, which reports the command as `exec logs` does once it is over, exits `6` once it is refused, and `4` again when `--timeout` (default 5m) ends with it still held, being verified, or not yet dispatched; `exec --wait` exits `4` in the same states when its approval wait ends, and as soon as the held command's WorkSession has ended; for `work-session create` the session already exists—wait for it to become active with `alpacon event wait --type work_session --target <id> --until activated,resumed --fail-fast --timeout 10m`, the first of the next actions it prints (or check it with `alpacon work-session describe <id>` when the token cannot subscribe to events), then follow the next one: `alpacon work-session use <id>` for a person's session, `--work-session <id>` on each command for an agent's, `alpacon kube login <cluster> --work-session <id>` for a cluster's—running `create` again with `--wait` would create a second session; for `work-session extend`, the session's current expiry is unchanged until the request is decided—check `alpacon work-session describe <id>` and re-run `extend` with a new reason once the request is no longer pending (`extend` has no `--wait`: the pending request is visible only to its approvers, not to the requester who filed it). Under `--output json`, a `{"status":"pending_approval", ...}` object is emitted. Returned by `exec` (and `websh` when running a command) on a sudo denial that created an approval request (`SUDO_APPROVAL_REQUIRED`, or `SUDO_INTENT_DEVIATION` when the command reads as off-purpose for the work session)—including when `exec --wait` ends with the request still open, whether the window elapsed or the CLI could not reach the server for a bounded run of polls—and by `work-session create` when the session lands pending (with or without `--use`) or when its `--wait` ends with the outcome still open, whether the window elapsed or the CLI could not reach the server for a bounded run of polls. Also returned by `kube login` when the work session it waits on is still pending when the wait ends; by `work-session extend` when the request is not auto-approved; by `alpacon event wait` when the wait times out or is interrupted, where what stays open is the awaited event rather than an approval, so its next actions name no approver; and by `alpacon exec logs` on a job still held for approval, or approved and not yet started—the outcome is still unknown in all of these |
| `5`  | Server busy with active user work—`alpacon agent restart` or `alpacon agent upgrade` was refused because the server has an open Websh/WebFTP session or in-flight command. Transient and retryable: retry when idle, or re-run with `--force` to override |
| `6`  | Not approved—an awaited approval settled without being granted (rejected, expired, revoked, cancelled, completed, or used by another submission), or the server rejected the command at one of its gates (command ACL, risk, approval, work session, or a missing file signature; see "When a command is denied"). Distinct from `4`: the outcome is final, so retrying the same request is refused again or only generates another approval request. Returned by `alpacon event wait`, by `work-session create --wait`, by `work-session create --use` when the session it created comes back already settled, by `kube login` when the work session it waits on is refused, and—when the command's own approval was refused or its window lapsed, a gate rejected it, the server denied it after submission (`status: denied`), or the server refused a script body on the command line (`use_file_execution`, see "When a command is denied")—by `exec`, by `websh` command mode, and by `alpacon exec logs`, and by `cp`, `edit` and `exec --file --from-server` when their download command is denied. Under `--output json` these paths emit an error envelope carrying the same `exit_code`; a rejected command's envelope also carries its `rejection_cause` as `error_code` and both `rejection_cause` and `rejection_gate` under `server` (see "When a command is denied"). For `work-session create`, the session already exists and outlives the refusal, so the CLI names `work-session describe <id>` and `work-session complete <id>` as next steps—not `work-session use <id>`, which only attaches an active session and a settled one can never become active again—on stderr as plain text, and under `--output json` both as `next_actions` and as `work_session_id` in the envelope's `context`. Also returned by `alpacon event wait` when the event or the current-state read lands in the type's failure set; with `--until`, only when `--fail-fast` keeps that set |
| `7`  | Purpose required—the verification gate held an agent's command and is asking what it is for, before any approval request exists. Distinct from `4`: nothing is pending on a human, nobody has been notified, and the next move belongs to the caller that submitted the command. Answer with `alpacon exec purpose <JOB_ID> "..."` within about a minute; `--wait` does not apply, because only the caller that submitted the command can answer. Pass `--purpose` on the original `exec` to state it up front and skip the question entirely. One purpose request per command: on silence the command takes the ordinary path, and a late or second answer is refused. Under `--output json`, a `{"status":"purpose_required", ...}` object is emitted carrying the command id, the seconds left (when the server reports the request's expiry), and what makes a purpose useful. `alpacon exec purpose` answers on the same contract, emitting `purpose_recorded` on stdout on success and a stderr envelope with `error_code` `purpose_refused` (exit `1`) when the request is already settled or the credential is not the one that submitted the command. Returned by `exec`, by `websh` command mode (which reaches the same handler through `RemoteExec` but has no `--purpose`, so a purpose request there can only be answered with `alpacon exec purpose`), and by `alpacon exec logs`—the only sight `--detach` has of a purpose request, and worth knowing because a held command sits for the length of the window before taking the ordinary path |
| `8`  | A newer release is available—returned only by `alpacon update --check`, which reports the newer version and installs nothing. Distinct from `1`: `1` means the check itself failed, `8` means it succeeded and found a newer version. The check prints what to run: `alpacon update` for a binary you placed yourself, and for one another tool owns, how to update through that tool |
| `9`  | MFA required—a person has to finish MFA in a browser before the action goes through. Returned by `alpacon kube mfa` when stdin or stderr is not a terminal, which prints the link and exits immediately, and when its wait ends before the MFA does. Nothing was refused and the link still works after the command exits: open it, finish MFA, and run the command again, which exits `0` once the MFA is fresh. Under `--output json` the error envelope carries `error_code` `mfa_required` and the link in `next_actions` |
| `10` | Command still running when `exec`, Websh command mode or `exec logs --wait` stopped waiting. Use `alpacon exec logs --wait JOB_ID` to wait again without submitting a second command. With `--output json`, check `error_code` on the last line of stderr. It is `command_still_running` when the CLI stops waiting and `remote_command_failed` when the remote command itself exits `10`. |
| `11` | Held behind the previous plan step—`exec` or Websh command mode sent a step of the work session's approved execution plan while the previous step's command had not finished, so the server held it with HTTP 409 and created no command. The CLI reads that previous command for up to 60 seconds and reports its state, then exits `11` whether it finished (with its status and exit code), ended without running or is still running when the 60 seconds end. With `--detach` it does not read that command and exits at once. Nothing is sent again: send the command once more when the previous step succeeded and it is still the next step, without `--upload` and `--overwrite` if `--upload` already wrote the script. Under `--output json`, stdout carries `{"status":"plan_step_waiting", ...}` with the previous command under `previous_command`. A remote command that exits `11` itself has already run, so do not send it again on the exit code alone: with `--output json`, the last line of stderr then has `error_code` `remote_command_failed`, and only a held command puts `plan_step_waiting` on stdout |

### Partial list output

If a later metric history request fails, `alpacon metric` prints the servers already read and exits 1. JSON output keeps the same object format and the original matching server count. The final stderr line carries the error envelope with `partial.count` set to the number of servers printed, including those without samples.

`webftp-log` shows `unknown` when the server has no byte count yet. JSON keeps `size` as `null`. A size of `0` means the file is empty.

When a paginated read fails part-way, `log`, `audit`, `webftp-log`, and `websh records` print the entries collected before the failure rather than nothing. Stdout carries the short list and stderr says how short it is. Under `--output json`, stdout carries the rows as a plain array and stderr ends with an error envelope carrying `partial.count`, the number of rows already printed, instead of a warning line. The exit code is `1`, so a script reading their output has to check the exit code before taking the list for the whole answer.

## Contributing

```bash
git clone https://github.com/alpacax/alpacon-cli.git
cd alpacon-cli
go build
go test -count=1 ./...
```

### End-to-end tests against a live workspace

`sample_test_cli.sh` exercises the major commands (server lookup, exec, websh, cp) against a real Alpacon workspace. Copy it, fill in the workspace URL and target server at the top, and run:

```bash
cp sample_test_cli.sh test_cli.sh
$EDITOR test_cli.sh                              # set WORKSPACE_URL, SERVER_NAME
chmod +x test_cli.sh && ./test_cli.sh
```

Bug reports and feature requests welcome at [GitHub Issues](https://github.com/alpacax/alpacon-cli/issues).

## License

[MIT License](LICENSE). Copyright © 2026 AlpacaX Inc.
