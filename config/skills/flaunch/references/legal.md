# Static legal audit

Adapted from the method named in [NOTICE.md](../NOTICE.md). Check the product's legal claims against code and recorded facts. The owner decides legal questions, with counsel as needed.

## Checks

1. **Trace every legal claim to code or the owner's facts record.** Read the legal pages, sign-up consent and every email footer, including variants from shared templates. An unresolved claim is an owner task.
2. **Check the facts record for every provider the code reaches**: account, plan where a claim depends on it, region, data processing agreement, how it binds, its date. Published terms alone do not show which agreement binds the account.
3. **Verify MX and delivery for every published mailbox.** DNS routes mail; only a receipt confirms an address. Record the lookup and have the owner confirm receipt.
4. **Name the provider plan behind each plan-dependent claim** (backup and log retention vary by tier) and confirm the account is on it.
5. **Check residency claims against the full provider inventory**: identity, email and analytics as well as hosting and storage.
6. **No promotion in messages to people who are not customers** (invitees, signers): it can count as unsolicited marketing.
7. **A test fails when the code reaches a provider the policy does not list.**
8. **Each legal page has the content its kind requires.** Privacy policy: every applicable item of GDPR Articles 13 and 14, a legal basis per purpose, transfer safeguards, processors named, how changes are announced, and any processing agreement to Article 28(3). Terms: acceptable use, what the service does not promise, suspension and termination, liability, governing law, changes. Where the operator is established in the EU or UK, the operator's identity items, VAT number included, are reachable from every footer.

## Report

Write findings, owner tasks and clean coverage, in that order, with the Critical to Low scale of [security.md](security.md). A task still open at the end of the launch audit is a Medium finding until the owner settles it or accepts it as a dated risk; every later legal audit lists open accepted risks until they close.
