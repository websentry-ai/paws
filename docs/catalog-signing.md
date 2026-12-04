# Catalog signing

paws installs catalog skills from the paws backend, by content hash. The hash proves the files are the ones the
catalog names. It doesn't prove the catalog is honest: whoever controls the backend or its database can change a
skill's files and its hash together, and every laptop installs the result. Catalog signing closes that gap. Each skill
version is also signed outside the backend, by a GitHub Actions workflow that signs as itself, with no key anyone holds,
and paws refuses files the signature doesn't vouch for.

## Threat model

| Attacker | Hash pin only | With signing |
|---|---|---|
| Writes to the database (SQL injection, a leaked DB password, a bad migration): new files and a matching hash, or a policy pointed at other files | installs | refused: no valid signature for those files |
| Changes stored files or a restored backup | refused only if the hash is left alone | refused |
| Runs code in the web pods or the daily job | installs | refused: the server can't get a certificate in the signing workflow's name |
| Sits between laptop and backend (CDN, proxy, TLS interception) and can rewrite the config too | installs | refused |
| Runs the signing workflow on another branch, a fork or another workflow file | n/a | refused: the certificate names that ref or file, and both the backend and the CLI accept only `sign-catalog.yml` on `main` |

Options considered:

1. **Hash pins only** (before this). Stops a corrupted download, not a dishonest server.
2. **A signing key on the server** (an env var, or a KMS key the pods may use). Whoever owns the server signs.
3. **An offline key held by a person**, signing each version. The strongest, but the catalog moves to upstream's newest
   commit every day (catalog follows upstream), so someone would sign daily.
4. **A KMS key only a GitHub Actions role may use.** Works, but it needs a key, a role, a key policy, secrets and their
   rotation, and the AWS account's admins can still rewrite the key policy.
5. **Sigstore keyless signing from GitHub Actions**, like paws's own releases. Chosen: there is no key to steal or
   rotate, every signature is in a public log, and setup needs nothing.

## How it works

**The signer's identity.** `.github/workflows/sign-catalog.yml` in `websentry-ai/paws-backend`, run on `main`. GitHub
gives the job an OIDC token naming the repository, the ref and the workflow file. Fulcio, Sigstore's certificate
authority, turns that token into a short-lived certificate whose identity is
`https://github.com/websentry-ai/paws-backend/.github/workflows/sign-catalog.yml@refs/heads/main`, issued through
`https://token.actions.githubusercontent.com`. cosign signs with a key that exists for that one job, and the signature
goes into Rekor, Sigstore's public transparency log. Changing what the workflow signs means a reviewed change on `main`.

**The manifest.** What gets signed, per skill version: compact JSON, sorted keys, ASCII only
(`paws_portal/catalog_signing.py` in paws-backend):

```json
{"content_hash":"sha256:…","files":[{"exec":false,"path":"SKILL.md","sha256":"…","size":61}],
 "skill":"tidy","source":{"commit":"…","dir":"skills/tidy","repo":"github.com/acme/skills"},
 "type":"paws.skill-version","v":1}
```

It names the skill, so one skill's signed files can't be installed as another. It covers each file's executable bit,
which the content hash leaves out. `source` records where the signer read the files.

**The signer.** `scripts/sign_catalog.py` in paws-backend, run by the workflow daily at 05:15 UTC (after the daily job
adds versions) and by hand after a staged catalog push. It asks the backend which versions are unsigned, and trusts
nothing else the backend says. For each version:

1. The repo and folder come from `scripts/catalog_sources.json`, which changes only through a reviewed pull request.
   A skill not listed there stays unsigned. A skill that moved lists its old places too.
2. The version's commit must be on that repo's default branch (GitHub's compare API). GitHub serves a commit from a fork
   or an open pull request by its sha too, so a fetchable commit proves nothing. The default branch's head is checked
   as well, for a version with no commit (new files from a catalog push) or one a force-push moved.
3. It fetches the folder with git and hashes it the way paws does. Only files that hash to the version's content hash
   are signed. A refusal, or a version laptops install that stays unsigned, fails the job, and GitHub emails about it.
4. It uploads `{content_hash, manifest, bundle}`, the Sigstore bundle holding the certificate, the signature and the
   Rekor entry.

**The backend.** It knows the signer by the workflow's GitHub Actions OIDC token, which it checks against GitHub's
published keys: audience `https://paws-api.getunbound.ai`, repository `websentry-ai/paws-backend` (and its id), ref
`refs/heads/main`, workflow file `sign-catalog.yml`. No secret is shared. It stores an upload only when the bundle's
certificate names the signing workflow on main, its signature verifies over the manifest, and the manifest is exactly
the one of the files it serves. It serves the signatures with the files at `GET /paws/v1/skill-files/<content_hash>`
(cached for good once signed, never while unsigned). Once `PAWS_SIGNED_CATALOG_ONLY` is on, the daily job moves the
catalog only to signed versions: to the newest commit when it is signed, else to the folder's state one commit before it
when that is signed, so a revert upstream is never skipped over. A new upstream commit then reaches the catalog a day
later than before. A catalog push with new files goes in three steps: `catalog_push --stage` stores the files and
publishes nothing, the workflow signs them, and the push publishes them; a push of an unsigned version is refused.

**The CLI.** `internal/pack/signature.go`, with [sigstore-go](https://github.com/sigstore/sigstore-go) v1.3.0. After a
download hashes to its pin, paws verifies each bundle offline against the Sigstore trusted root built into the binary
(`internal/pack/sigstore_trusted_root.json`: Fulcio's certificate authorities, Rekor's keys and the timestamp
authority). It needs the certificate chain, a Rekor entry and a trusted timestamp, the signature over the manifest, and
the signing workflow's identity on main. Then the manifest must name this skill, this hash, and exactly these files
with these modes. Every catalog install goes through this check: `paws add` (upstream and Unbound-written skills alike)
and `paws sync`. A refused skill isn't written, its rules don't go live, and an installed older version keeps serving:

```
skipped humanizer: its files are not signed by Unbound's catalog signing workflow; not installed
refusing to install tidy: its signature is for tidy sha256:539b…, not tidy sha256:867f…; the files may have been changed on the paws server
```

A bundle that verifies but names another signer, or covers other files, is refused always. A bundle that doesn't verify
at all (a forgery, or a key this build's trusted root lacks) counts as no signature: allowed until signatures are
required, then refused. A copy installed with a valid signature is marked so (`signed` in `.paws-skill.json`; the mark goes only to the
skill name, files and modes the signature named), and paws never replaces it with files no signature vouches for, before the cutover too: a server that strips the signature of an
update can't swap a signed skill out.

**Trusted root updates.** Each release refreshes the built-in trusted root ([releases.md](releases.md)). If Sigstore
rotates a key before a paws release carries it, put the new trusted root at `$PAWS_HOME/sigstore-trusted-root.json`
(the output of `gh attestation trusted-root | head -1`): paws uses that file instead of the built-in one while it exists.

## Rollout

Each step is safe on its own; nothing changes for laptops until step 3.

1. paws-backend: the signatures table, the endpoints and the signing workflow. Deploy. The workflow signs every version
   it can from the next run on; its job summary lists what it skipped and which of those laptops install (`in use`).
2. paws CLI: the check. Until a release requires signatures, an unsigned skill installs as before. paws refuses a
   bundle that verifies but doesn't vouch for the files, and unsigned files in place of a copy that was signed.
3. When no in-use version is unsigned, turn on `PAWS_SIGNED_CATALOG_ONLY` in paws-backend's prod values, then release a
   CLI with `requireSignatures = true`. From then on paws refuses unsigned files. `PAWS_REQUIRE_SIGNED_SKILLS=1` turns
   that on early, for one laptop or a test run. Nothing turns it off. A copy installed before then, not marked signed,
   is downloaded again with its signature and checked once, and a portal config applied before is applied again.

During the rollout a server can still strip the signature of a skill a laptop never installed signed, and CLIs from
before step 2 never check. Signing fully protects laptops once they run a CLI from step 3. No AWS resource, secret or GitHub setting is needed at any step.

## What is still trusted

- **The paws binary and how it is built and released.** The signer identity and the trusted root are in it.
- **Upstream repos.** paws signs what a skill's repo has on its default branch, and the catalog follows upstream daily
  without review. A malicious upstream commit gets signed like any other.
- **GitHub and Sigstore.** GitHub issues the OIDC token and runs the workflow; Fulcio certifies it. Everyone who can
  push to paws-backend's `main` can change what the workflow signs, and the reviewers of
  `scripts/catalog_sources.json` decide where skills come from. Every signature is public in Rekor, so a bad one can be
  found afterwards.
- **Freshness.** A signature says the files were once on the skill's default branch, not that they are the newest
  version. A server can keep serving an older signed version, hold back an update, or have the signer sign any past
  commit of that branch, a reverted one included.
- **Everything around the skill files.** Rule files, triggers, checks and digests come from the server unsigned. A
  digest is text that reaches the agent, so a dishonest server can still steer the agent through it.
