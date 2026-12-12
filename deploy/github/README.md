# GitHub settings

`ruleset-main.json` is the live repository ruleset `main` (id 26997222). Apply after an edit:

```sh
gh api -X PUT repos/taskqorg/fleet/rulesets/26997222 --input deploy/github/ruleset-main.json
```

Rationale: [delivery pipeline, section 1](../../docs/designs/fleet-delivery-pipeline.md#1-merge-ruleset-and-merge-queue).

## GitHub read connection

1. In the `taskqorg` organization settings, create a private GitHub App. Disable webhooks. Grant **Read-only** on **Actions**, **Checks**, **Commit statuses**, **Contents**, **Metadata** and **Pull requests** under repository permissions, and **Self-hosted runners** (`organization_self_hosted_runners`) under organization permissions. The App’s permissions are otherwise frozen. Leave all other permissions unset. Use a dedicated App for this connection. The publisher and design verifier keep their own Apps.
2. Install the App on the repositories Fleet reads. Copy the numeric App ID from the App settings and the numeric installation ID from the installation settings URL. Generate an App private key and save the downloaded PEM in a private local file.
3. On the owner’s Mac, replace the invented IDs and the example file path below. The command places the credential in the clipboard.

   ```sh
   printf 'github-app: %s:%s:%s' '12345' '67890' "$(base64 < '/private/path/to/app.pem' | tr -d '\n')" | pbcopy
   ```

4. In Fleet, open **System → Connections & keys → github** (or the existing `github-<owner>` connection for that owner). Paste into **Add key** and save. Clear the clipboard afterward with `pbcopy </dev/null`. Fleet shows the App key’s fingerprint and stores the credential encrypted on the coordinator host. Keep the PEM and bundled value out of chat, logs and task attachments.
5. Through that connection, read a known pull request, a check, a workflow run, a commit status, repository contents and the organization runner list (`org_runners`). For an existing installation, add and approve the runner permission after the gateway release that supports it is installed. Fleet refreshes installation tokens on demand. A failed mint or a permission mismatch appears in Problems under the connection key. Correct the App configuration or set the App key to **Draining** to restore use of an active personal token while investigating.
6. Once those reads succeed through the App key and the connection has no open key Problem, set the old fine-grained token to **Draining** in Fleet. Confirm the reads again, retire the old token in Fleet, then revoke it in GitHub. For App key rotation, add the new PEM as an App credential, drain the old App key, confirm reads through the new key, then retire and revoke the old key.

When restoring from Fleet’s encrypted secret backup, restore the separate `.github-app-wrapping-key` file in the secret directory alongside the encrypted connection key files.

[GitHub App registration](https://docs.github.com/en/apps/creating-github-apps/registering-a-github-app/registering-a-github-app) · [Installation tokens](https://docs.github.com/en/apps/creating-github-apps/authenticating-with-a-github-app/generating-an-installation-access-token-for-a-github-app)
