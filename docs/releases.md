# Release paws

## Prepare a release

1. Set a newer version in `npm/package.json`, refresh the Sigstore trusted root that checks catalog signatures
   ([catalog-signing.md](catalog-signing.md)), and merge both to `main`:

   ```bash
   gh attestation trusted-root | head -1 | python3 -m json.tool > internal/pack/sigstore_trusted_root.json
   ```

   `gh attestation trusted-root` fetches it through Sigstore's TUF repository and checks it; the first line is the
   public-good instance (`fulcio.sigstore.dev`). A diff there means Sigstore added or rotated a key.
2. Run **CI and release** from the Actions page with branch `main`, or run:

   ```bash
   gh workflow run ci.yml --ref main
   ```

The workflow rejects versions that are equal to or older than any npm
version, or older than a GitHub release tag. Tests run before any tag,
GitHub release, or npm publication is created. Pushes and pull requests run
checks only.

GoReleaser builds macOS, Linux, and Windows binaries for x64 and arm64. It
uploads the archives, two `unbound-paws_*_darwin_*` archives for the Homebrew
cask, `checksums.txt` and its signature (see "Signatures and provenance") to
`v<VERSION>`. The npm wrapper
uses that same version and downloads those assets. Stable versions publish
to `latest`. Prereleases publish to `next`.

Make the repository public before a release. The workflow checks visibility
because npm users need anonymous access to GitHub release downloads.

## npm trusted publishing

The workflow publishes with npm trusted publishing: npm trusts this repository's
`ci.yml` through GitHub's OIDC token, so there is no npm token to store, leak or
rotate, and every version gets a provenance statement. An owner of `unbound-paws`
sets it up once on npmjs.com:

1. Open the package's **Settings**, then **Trusted Publisher**, and choose
   **GitHub Actions**.
2. Enter organization `websentry-ai`, repository `paws`, workflow filename
   `ci.yml`, and leave the environment empty. Save.
3. Optional, once a release has gone out this way: under **Publishing access**,
   choose **Require two-factor authentication and disallow tokens**, then delete
   the old `NPM_TOKEN` repository secret.

If the trusted publisher is missing, `npm publish` fails with a 404 or an
authentication error after the GitHub release is made; add it and rerun the
same workflow run (see below). To release binaries without npm, run the
workflow with **Publish to npm after releasing the binaries** unchecked:

```bash
gh workflow run ci.yml --ref main -f publish_npm=false
```

## macOS signing and Homebrew

GoReleaser signs every macOS binary with the Developer ID certificate and
notarizes it with Apple, from the Linux runner. It also commits a cask to
[websentry-ai/homebrew-tap](https://github.com/websentry-ai/homebrew-tap), so
`brew install --cask websentry-ai/tap/unbound-paws` installs the new version.
Without the secrets below, the macOS binaries ship unsigned and the cask isn't
published; nothing else changes. macOS refuses to run an unnotarized binary that
a cask downloaded, so the cask goes out only together with notarization.

The secrets live in a GitHub environment named `release`, not in the
repository, so only the release job on `main` can read them; a workflow pushed
on another branch can't. Create it once under **Settings**, then
**Environments**, then **New environment** `release`: under **Deployment
branches and tags** choose **Selected branches and tags** and add `main`.
Optionally add yourself under **Required reviewers**, so each release waits for
your approval before it gets the certificate.

Set that branch rule before adding any secret: a run that names an environment
which doesn't exist yet creates it with no rules. Don't add these names as
repository secrets either. Then set the secrets in it. Pipe each value straight into `gh secret set` so it
never lands in a file or the shell history:

1. **Developer ID certificate.** Create a *Developer ID Application*
   certificate in the Apple Developer account, then export it with its private
   key from Keychain Access as a `.p12` with a password.

   ```bash
   base64 -i DeveloperID.p12 | gh secret set MACOS_SIGN_P12 --env release --repo websentry-ai/paws
   gh secret set MACOS_SIGN_PASSWORD --env release --repo websentry-ai/paws   # prompts for the .p12 password
   ```

2. **Notary key.** In App Store Connect, open **Users and Access**, then
   **Integrations**, then **App Store Connect API**, and generate a team key
   with **Developer** access. Apple lets you download the `.p8` once.

   ```bash
   base64 -i AuthKey_XXXXXXXXXX.p8 | gh secret set MACOS_NOTARY_KEY --env release --repo websentry-ai/paws
   gh secret set MACOS_NOTARY_KEY_ID --env release --repo websentry-ai/paws      # the key ID, XXXXXXXXXX
   gh secret set MACOS_NOTARY_ISSUER_ID --env release --repo websentry-ai/paws   # the issuer ID above the keys table
   ```

3. **Tap token.** Create a fine-grained personal access token with resource
   owner `websentry-ai`, access to `homebrew-tap` only, and **Contents: Read and
   write**.

   ```bash
   gh secret set HOMEBREW_TAP_TOKEN --env release --repo websentry-ai/paws
   ```

The release waits for Apple's verdict, up to 20 minutes per binary, so a
rejected binary fails the release instead of shipping. After a release, check on
a Mac:

```bash
brew install --cask websentry-ai/tap/unbound-paws
unbound-paws version
codesign -dv --verbose=2 "$(command -v unbound-paws)" 2>&1 | grep Authority   # Developer ID Application: ...
spctl -a -vvv -t install "$(command -v unbound-paws)"                          # source=Notarized Developer ID
```

## Signatures and provenance

The release job signs `checksums.txt` with Sigstore keyless signing. cosign
gets a short-lived certificate for the job's GitHub OIDC identity
(`.github/workflows/ci.yml` on `main`) and records the signature in the public
Rekor log. The release carries the result as `checksums.txt.sigstore.json`.
There is no signing key to store or leak. The job also creates a GitHub build
provenance attestation for every archive listed in `checksums.txt`.

`install.sh` checks the signature when `cosign` is on `PATH`, and stops if the
check fails. Without cosign it checks only the sha256 values, as before.
Releases up to 0.5.2 carry no signature.

To check a download by hand, put the archive, `checksums.txt` and
`checksums.txt.sigstore.json` from the same release in one folder:

```bash
cosign verify-blob --bundle checksums.txt.sigstore.json \
  --certificate-identity https://github.com/websentry-ai/paws/.github/workflows/ci.yml@refs/heads/main \
  --certificate-oidc-issuer https://token.actions.githubusercontent.com \
  checksums.txt
sha256sum --ignore-missing -c checksums.txt     # macOS: shasum -a 256 --ignore-missing -c checksums.txt
gh attestation verify paws_<VERSION>_linux_amd64.tar.gz --repo websentry-ai/paws
```

The first command proves that this repository's release workflow on `main`
signed `checksums.txt`. The second proves that the archive matches it. The
third checks the provenance attestation, which names the workflow run and the
commit that built the archive.

## Verify the install

CI builds all six archives and tests npm installation on Linux without an
agent login. Run the same smoke check locally with GoReleaser, Go, Node,
and Python 3.11 or newer:

```bash
python3 .github/release/smoke.py
```

The check verifies archive contents and checksums, installs the package with
a fresh npm cache, runs `init`, and confirms the hook binary survives cache
removal. It also rejects corrupted checksums and verifies a retry works
after the checksums are restored. Nothing is published.

After publishing, use a new device with Node 18 or newer and Claude Code:

```bash
npx --yes unbound-paws@latest version
npx --yes unbound-paws@latest init
```

For a prerelease, use `@next`. Ask Claude Code to install the writing pack
and make a commit. Confirm that the humanizer skill loads before the commit.

## Retry a failed npm publication

If binaries were released but npm publication failed, fix the trusted
publisher setting and rerun the same workflow run. It reuses the existing GitHub release,
and makes the provenance attestation again from that release's `checksums.txt`.
An existing tag must point at the tested commit. After a version has been
published to npm, bump `npm/package.json` before another release.
