# Security Policy

## Supported Versions

Security fixes go into `main` and the next release. Please check that the issue
still exists on `main` or in the latest release before reporting it.

## Reporting a Vulnerability

1. Email maintainers@aibrix.ai with the affected version, the impact, and the
   steps you ran to reproduce the issue. If you already have a fix, you can skip
   the email and open a pull request.
2. If we confirm the issue, we will ask you to open a public pull request with
   the fix. If you would rather not write the fix, tell us and we will handle it.
3. Mention @Jeffwan in the pull request for review. Describe the problem and the
   fix, and leave out working exploit code.

Security fixes do not need an issue labeled `triage/accepted` first. All other
[contribution requirements](CONTRIBUTING.md) apply.

## Credit

We credit the first person to report an issue in the pull request or release
notes. If you need a CVE, submit the
[GitHub advisory form](https://github.com/vllm-project/aibrix/security/advisories/new)
after the fix is merged and link the pull request. We will review it and request
the CVE. We do not offer a bug bounty.
