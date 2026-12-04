# Catalog signing

paws installs catalog skills from the paws backend, by content hash. The hash proves the files are the ones the
catalog names. It doesn't prove the catalog is honest: whoever controls the backend or its database can change a
skill's files and its hash together, and every laptop installs the result. Catalog signing closes that gap. Each skill
version is also signed, outside the backend, with a key the backend can't use, and paws refuses files the signature
doesn't vouch for.

## Threat model

| Attacker | Hash pin only | With signing |
|---|---|---|
| Writes to the database (SQL injection, a leaked DB password, a bad migration): new files and a matching hash, or a policy pointed at other files | installs | refused: no valid signature for those files |
| Changes stored files or a restored backup | refused only if the hash is left alone | refused |
| Runs code in the web pods or the daily job | installs | refused: the pods have no `kms:Sign` on the key |
| Sits between laptop and backend (CDN, proxy, TLS interception) and can rewrite the config too | installs | refused |
| Steals the signing workflow's backend token | n/a | nothing: the backend stores only signatures that verify, and the CLI checks them anyway |

Options considered:

1. **Hash pins only** (before this). Stops a corrupted download, not a dishonest server.
2. **A signing key on the server** (an env var, or a KMS key the pods may use). Whoever owns the server signs.
3. **An offline key held by a person**, signing each version. The strongest, but the catalog moves to upstream's newest
   commit every day (catalog follows upstream), so someone would sign daily.
4. **Sigstore keyless signing** from GitHub Actions. Works, but the CLI would carry sigstore's trust roots and
   transparency-log checks. Plain ECDSA keeps the check to Go's standard library.
5. **A KMS key only a GitHub Actions workflow may use, signing what it reads from GitHub itself.** Chosen.

## How it works

**The key.** An ECDSA P-256 key in AWS KMS (`alias/paws-catalog-signing`, us-west-2). The key policy gives `kms:Sign`
to one principal only: the `paws-catalog-signer` role, which trusts only GitHub Actions jobs of
`websentry-ai/paws-backend` in the `catalog-signing` environment. That environment's branch policy, which allows only
`main`, is what keeps a branch with a changed signer away from the key: set it before any secret. The account root keeps
admin rights on the key but not `kms:Sign`, so no IAM policy can grant signing to anyone else, the web pods included.
KMS signs a SHA-256 digest, so a manifest's size never matters.

**The manifest.** What gets signed, per skill version: compact JSON, sorted keys, ASCII only
(`paws_portal/catalog_signing.py` in paws-backend):

```json
{"content_hash":"sha256:…","files":[{"exec":false,"path":"SKILL.md","sha256":"…","size":61}],
 "skill":"tidy","source":{"commit":"…","dir":"skills/tidy","repo":"github.com/acme/skills"},
 "type":"paws.skill-version","v":1}
```

It names the skill, so one skill's signed files can't be installed as another. It covers each file's executable bit,
which the content hash leaves out. `source` records where the signer read the files.

**The signer.** `scripts/sign_catalog.py` in paws-backend, run by `.github/workflows/sign-catalog.yml` daily at 05:15
UTC (after the daily job adds versions) and by hand after a staged catalog push. It asks the backend which versions its key
has not signed, and trusts nothing else the backend says. For each version:

1. The repo and folder come from `scripts/catalog_sources.json`, which changes only through a reviewed pull request.
   A skill not listed there stays unsigned. A skill that moved lists its old places too.
2. The version's commit must be on that repo's default branch (GitHub's compare API). GitHub serves a commit from a fork
   or an open pull request by its sha too, so a fetchable commit proves nothing. A version with no commit (new files
   from a catalog push) is checked at the default branch's head instead.
3. It fetches the folder at that commit with git and hashes it the way paws does. Only files that hash to the version's
   content hash are signed. A mismatch on a version laptops install fails the job, and GitHub emails about it.
4. It uploads `{content_hash, key_id, manifest, signature}`. The backend stores it only if the key is one it trusts,
   the signature verifies, and the manifest is exactly the one of the files it serves, so it never serves a
   signature laptops would refuse.

**The backend.** Stores one signature per version and key (`skill_signature`) and serves them at
`GET /paws/v1/skill-signatures/<content_hash>`. Once it trusts a key, the daily job moves the catalog only to signed
versions, so a new install never gets files the CLI would refuse: to the newest commit when it is signed, else to the
folder's state one commit before it when that is signed, so a revert upstream is never skipped over. A new upstream
commit reaches the catalog a day later than before. A catalog push with new files goes in three
steps: `catalog_push --stage` stores the files and publishes nothing, the workflow signs them, and the push publishes
them. A push that skips the stage lists its unsigned skills in its result.

**The CLI.** `internal/pack/signature.go`. After a download hashes to its pin, paws fetches the signatures and keeps
the ones by keys built into the binary (`signingKeys`; a key's id is the first 16 hex digits of the sha256 of its DER
public key, worked out from the key, never taken from the server). It accepts the files when one of those signatures
verifies and its manifest names this skill, this hash, and exactly these files with these modes. Every catalog install
goes through this check: `paws add` (upstream and Unbound-written skills alike) and `paws sync`. A refused skill isn't
written, its rules don't go live, and an installed older version keeps serving:

```
skipped humanizer: its files are not signed by Unbound's catalog key; not installed
refusing to install humanizer: its catalog signature does not verify; the files may have been changed on the paws server
```

**Rotation.** Add the new public key to the CLI and the backend, release, point the workflow at the new key. Versions
then carry both signatures, and a CLI that knows either key accepts them. Drop the old key a release later.

## Rollout

Each step is safe on its own; nothing changes for laptops until step 4.

1. paws-backend: the signatures table, its endpoints and the signing workflow. Deploy. `SIGNING_KEYS` is empty, so the
   upload endpoint answers 503 and the daily job works as before; the workflow is a no-op until its environment has
   secrets.
2. paws CLI: the check. With no built-in key, every signature is by an unknown key, and unsigned files install as
   before. From the first release that trusts a key, paws refuses a signature by it that doesn't check out, and a
   failed signature read (other than an older backend's 404).
3. AWS and GitHub setup (below).
4. Put the key's public PEM in `SIGNING_KEYS` (paws-backend) and `signingKeys` (paws). Deploy and release. The workflow
   signs everything it can; its job summary lists what it skipped and which of those laptops install (`in use`).
5. When no in-use version is unsigned, release a CLI with `requireSignatures = true`. From then on paws refuses
   unsigned files. `PAWS_REQUIRE_SIGNED_SKILLS=1` turns that on early, for one laptop or a test run. Nothing turns it off.
   A copy installed before the cutover is not downloaded again while its hash stays the same, so that release should
   also check each installed copy once against the signatures.

During the rollout a server can still strip signatures, and CLIs from before step 2 never check. Signing protects
laptops once they run a CLI from step 5.

## Setup (AWS account 228304386839, us-west-2)

Terraform, for unbound-infra:

```hcl
data "aws_caller_identity" "current" {}
data "aws_iam_openid_connect_provider" "github" { url = "https://token.actions.githubusercontent.com" }

resource "aws_iam_role" "paws_catalog_signer" {
  name                 = "paws-catalog-signer"
  max_session_duration = 3600
  assume_role_policy = jsonencode({
    Version = "2012-10-17"
    Statement = [{
      Effect    = "Allow"
      Action    = "sts:AssumeRoleWithWebIdentity"
      Principal = { Federated = data.aws_iam_openid_connect_provider.github.arn }
      Condition = { StringEquals = {
        "token.actions.githubusercontent.com:aud" = "sts.amazonaws.com"
        # paws-backend's ID-qualified subject (gh api repos/websentry-ai/paws-backend/actions/oidc/customization/sub)
        "token.actions.githubusercontent.com:sub" = "repo:websentry-ai@131423224/paws-backend@1442601729:environment:catalog-signing"
      } }
    }]
  })
}

resource "aws_kms_key" "paws_catalog_signing" {
  description              = "paws catalog signing: only the paws-backend catalog-signing workflow may sign"
  key_usage                = "SIGN_VERIFY"
  customer_master_key_spec = "ECC_NIST_P256"
  deletion_window_in_days  = 30
  policy = jsonencode({
    Version = "2012-10-17"
    Statement = [
      {
        Sid       = "AdministerButNeverSign"
        Effect    = "Allow"
        Principal = { AWS = "arn:aws:iam::${data.aws_caller_identity.current.account_id}:root" }
        Action = ["kms:Describe*", "kms:List*", "kms:GetKeyPolicy", "kms:GetPublicKey", "kms:Verify",
          "kms:PutKeyPolicy", "kms:TagResource", "kms:UntagResource", "kms:EnableKey", "kms:DisableKey",
          "kms:UpdateKeyDescription", "kms:CreateAlias", "kms:DeleteAlias", "kms:UpdateAlias",
          "kms:ScheduleKeyDeletion", "kms:CancelKeyDeletion"]
        Resource = "*"
      },
      {
        Sid       = "SignOnlyFromTheCatalogSigningWorkflow"
        Effect    = "Allow"
        Principal = { AWS = aws_iam_role.paws_catalog_signer.arn }
        Action    = ["kms:Sign", "kms:GetPublicKey", "kms:DescribeKey"]
        Resource  = "*"
      },
    ]
  })
}

resource "aws_kms_alias" "paws_catalog_signing" {
  name          = "alias/paws-catalog-signing"
  target_key_id = aws_kms_key.paws_catalog_signing.key_id
}

output "paws_catalog_signer_role_arn" { value = aws_iam_role.paws_catalog_signer.arn }
output "paws_catalog_signing_key_arn" { value = aws_kms_key.paws_catalog_signing.arn }
```

Then, with the outputs:

```bash
# The public key, for SIGNING_KEYS (paws-backend) and signingKeys (paws).
aws kms get-public-key --region us-west-2 --key-id alias/paws-catalog-signing --query PublicKey --output text \
  | base64 -d | openssl pkey -pubin -inform DER -outform PEM

# The environment the role trusts, limited to main.
gh api -X PUT repos/websentry-ai/paws-backend/environments/catalog-signing \
  -F 'deployment_branch_policy[protected_branches]=false' -F 'deployment_branch_policy[custom_branch_policies]=true'
gh api -X POST repos/websentry-ai/paws-backend/environments/catalog-signing/deployment-branch-policies \
  -f name=main -f type=branch

# The workflow's secrets, and the token's hash for the backend.
TOKEN=$(python3 -c 'import secrets; print(secrets.token_urlsafe(32))')
gh secret set PAWS_CATALOG_SIGNER_TOKEN -R websentry-ai/paws-backend --env catalog-signing --body "$TOKEN"
gh secret set CATALOG_SIGNING_ROLE_ARN -R websentry-ai/paws-backend --env catalog-signing --body "<role arn>"
gh secret set CATALOG_SIGNING_KEY_ARN -R websentry-ai/paws-backend --env catalog-signing --body "<key arn>"
HASH=$(printf %s "$TOKEN" | shasum -a 256 | cut -d' ' -f1)
# Straight through, so the prod secret never lands in a file.
aws secretsmanager put-secret-value --secret-id prod/paws-backend --secret-string "$(
  aws secretsmanager get-secret-value --secret-id prod/paws-backend --query SecretString --output text \
    | jq -c --arg h "$HASH" '. + {PAWS_CATALOG_SIGNER_TOKEN_SHA256: $h}')"
unset TOKEN HASH
```

The ExternalSecret picks up the new key within an hour; the pods read it at their next restart (the next deploy).
Then run Actions > Sign catalog once by hand and read its summary.

## What is still trusted

- **The paws binary and how it is built and released.** The public keys are in it.
- **Upstream repos.** paws signs what a skill's repo has on its default branch, and the catalog follows upstream daily
  without review. A malicious upstream commit gets signed like any other.
- **GitHub**, the `catalog-signing` environment's settings, everyone who can push to paws-backend's `main`, and the
  reviewers of `scripts/catalog_sources.json`.
- **AWS admins of the account.** They can change the key policy and then sign. Watch CloudTrail for `PutKeyPolicy` on
  this key and for `Sign` by anything but `paws-catalog-signer`.
- **Freshness.** A signature says the files were once on the skill's default branch, not that they are the newest
  version. A server can keep serving an older signed version, hold back an update, or have the signer sign any past
  commit of that branch, a reverted one included.
- **Everything around the skill files.** Rule files, triggers, checks and digests come from the server unsigned. A
  digest is text that reaches the agent, so a dishonest server can still steer the agent through it.
