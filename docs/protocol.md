# Crawler ABI 1 and 2

A package contains `plugin.wasm` and `plugin.json`. The host pins the WASM
SHA-256 and reads the descriptor from `describe`. Editing the JSON file does
not change the installed permissions. Both versions use the Extism JSON
import `extism:host/user.call` and the exports `describe`, `validate_config`
and `run`, returning status 0 on success or 1 on failure.

The descriptor carries `id`, `version`, `abi`, `hosts` and `config_schema`.
ABI 2 adds optional `redirects`. ABI 1 plugins keep their legacy host globs
and cannot declare redirects. A manager supporting ABI 2 runs both versions
and passes the declared ABI to each run. Older managers reject ABI 2 before
execution. Upgrade the manager before installing a plugin requiring ABI 2.
Keep the source ID and use the new WASM digest. No State migration is needed.

Run input is `{abi, source, run, config, state, previous_revision}`.
Exports return {status:"no_change"} or {status:"candidate", state, metadata, tags:[]}. The host buffers candidate operations until snapshot commit. State is opaque JSON, default maximum 1 MiB. No-change and failure discard pending state.

Host request: {op, path?, handle?, data?, offset?, limit?, url?, method?, headers?, body?, size?, sha256?}. Host response: {error?, handle?, data?, size?, sha256?, status?, headers?, entries?}. Response headers are forwarded in full, capped at 64 entries and 8 KiB per value, ordered by name so truncation is deterministic; multi-valued headers yield their first value. The cap bounds what an upstream can make the host build and is not a confidentiality boundary: a plugin already reads the whole body and chooses its own request headers. Plugins may therefore send Range and read the resulting Content-Range, which is the only place a partial response reports the full object size. Byte fields use base64 JSON encoding. Each data chunk is at most 1 MiB. Error means the operation failed; plugins must propagate errors.

Operations: http (response body staged, handle returned); create; read; write (append only); close; stat; previous_file; previous_artifact; list_files; publish_file; publish_artifact; delete_file; progress. Previous reads are immutable. publish operations use an existing staged handle. Paths are relative slash paths, never empty/absolute, and cannot contain dot segments, backslashes, NUL or symlinks. list_files uses offset/limit and entries {path,size,sha256}. Artifacts are replaced as a complete set by each candidate; files inherit the previous complete view. No filesystem paths, SQL or storage credentials cross this boundary.

## Network authorization

The ABI 2 descriptor and source YAML use the same network fields. Each new
request, including a retry, must match both sets of `hosts`. A redirect rule
does not grant direct access. Matching uses the concrete host pair on each
side, so a deployment may grant narrower permissions.

```yaml
hosts: [origin.example.com]
redirects:
  - from: origin.example.com
    to: "*.cdn.example.com"
```

* Use exact host names or explicit `host:port` entries. IP literals and
  explicit ports require exact entries. DNS regexps use `re:` with a full,
  case-insensitive Go regexp match, e.g. `'re:node[1-3]\.example\.com'`.
  Quote YAML regexps with single quotes. Invalid and empty-matching patterns
  fail validation. Only `from` and `to` also accept a leading `*.` matching
  exactly one DNS label. ABI 1 descriptor globs still match hosts or hostnames.
* An omitted list uses that side's host grants for each redirect destination.
  An explicit `[]` on either side denies all redirects. Null is invalid.
  Each explicit rule has both `from` and `to`. Never combine two rules to
  approve one pair.
* **Public reads** use endpoint matching only when both lists are present,
  private targets are disabled, and the initial request is a bodyless
  HTTPS GET or HEAD on the default port with no query and no headers other
  than User-Agent, Accept and Range. Both sides must allow the initial host
  as a redirect origin before the first hop. This delegates routing to the
  upstream. Unlisted public HTTPS intermediates can receive requests.
  Both sides must approve the initial host and final destination as a pair
  before any response status, headers or bytes reach staging or the plugin.
  This final check cannot prevent the request reaching a rejected destination.
* **All other requests** use adjacent host pairs, including same-host
  redirects. Both policies must authorize each hop before it is sent.
  This includes POST, authenticated requests and private-target sources.
  A POST converted to GET stays in this mode. A 307 or 308 can replay
  the body, so grant such redirects only to trusted recipients.
* Public redirects and any chain crossing origins forward only Accept,
  User-Agent and Range, plus Content-Type and Content-Encoding for replayed
  bodies. They drop credentials and Referer. Upstream Location queries stay
  intact. The host verifies HTTPS certificates and hostnames at every hop,
  denies HTTPS downgrades and follows at most four redirects. By default it
  checks every resolved address for private and special-use space and dials
  only those checked IPs. Setting `allow_private_targets` enables private
  addresses and forces adjacent checks. It does not relax TLS.

## Staging and revisions

Downloads and writes share a cumulative staging quota. Host cancellation applies to network and WASM calls. Plugins cannot directly use Extism HTTP or filesystem access. Describe/config validation are read-only and have no host capabilities.

Revision snapshots contain files/, artifacts/, revision.json. Revision records include id, source, parent, created_at, plugin identity, state, metadata, files, artifacts, changes. The snapshot ID is stored in the catalog, not recursively in revision.json. Only complete pinned snapshots are publishable. Authorization never depends on artifact contents.

Tags are optional opaque strings supplied by plugins; the manager does not interpret upstream metadata to derive tags. Changes are recorded separately for files and artifacts.

Result may include an optional `message` (UTF-8 plain text, at most 4096 bytes). The host rejects oversized messages. It displays the message as a supplement to its own final outcome only for successful publication or `no_change`; validation, snapshot, commit failure or interruption must not display a success message. Omitted/blank messages retain the default outcome. Messages are kept in management run history, not Plugin State or business snapshots, and are not logged. Recovery may therefore display the default outcome if the final run record was not saved. This additive ABI v1 field is optional for old plugins; older hosts ignore it.
