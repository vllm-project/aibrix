## Pull Request Description
[Please provide a clear and concise description of your changes here]

## Related Issues
Resolves: #[Insert issue number(s)]

## Review Conduct
- [ ] I have read every change in this PR and can explain it.
- [ ] No agent will reply to reviews or push to this PR unless I have read and approved each reply and push.

## Verification

External contributors must test changes to executable code or deployable
configuration on a running Kubernetes cluster before marking the PR ready for
review. This applies equally to AI-assisted changes. Deploy the changed code
or manifests from the PR head and exercise the affected behavior.

Local Kind or Minikube and dedicated Kubernetes test clusters qualify. Use the
engine, GPU, scheduler, or storage backend the scenario depends on. Follow the
[live-cluster test guide](https://github.com/vllm-project/aibrix/blob/main/test/README.md#end-to-end-tests)
for setup and test commands.

A reviewing maintainer may waive the author-run requirement for a listed
maintainer or an open-source AIBrix user whose prior deployment a maintainer
has verified. The reviewing maintainer records the waiver in the PR. Changes
to CRDs, upgrade behavior, scheduling, routing, autoscaling, or inference-engine
integration require scenario-specific cluster evidence regardless of author.
Pure documentation changes use documentation checks.

Keep the PR in draft while required cluster verification is pending or failing.
Reviewers must confirm any required cluster evidence before approving the PR
for merge.

- Cluster verification status (`passed`, `failed`, `pending_external`, or `not_required`)
- Tested commit SHA and image tag or digest, when applicable
- Cluster type, Kubernetes version, and relevant backend or hardware
- Scenario, commands or steps, expected and observed results, and CI run or sanitized output
- Reason if verification is pending or its status is `not_required`
- Other checks and results

**Important: Before submitting, please complete the description above and review the checklist below.**

---

<details>
<summary><strong>Contribution Guidelines (Expand for Details)</strong></summary>

<p>We appreciate your contribution to aibrix! To ensure a smooth review process and maintain high code quality, please adhere to the following guidelines:</p>

<h3>Pull Request Title Format</h3>
<p>Your PR title should start with one of these prefixes to indicate the nature of the change:</p>
<ul>
    <li><code>[Bug]</code>: Corrections to existing functionality</li>
    <li><code>[CI]</code>: Changes to build process or CI pipeline</li>
    <li><code>[Docs]</code>: Updates or additions to documentation</li>
    <li><code>[API]</code>: Modifications to aibrix's API or interface</li>
    <li><code>[CLI]</code>: Changes or additions to the Command Line Interface</li>
    <li><code>[Feat]</code>: New functionality</li>
    <li><code>[Misc]</code>: For changes not covered above (use sparingly)</li>
</ul>
<p><em>Note: For changes spanning multiple categories, use multiple prefixes in order of importance.</em></p>

<h3>Submission Checklist</h3>
<ul>
    <li>[ ] PR title includes appropriate prefix(es)</li>
    <li>[ ] Changes are clearly explained in the PR description</li>
    <li>[ ] New and existing tests pass successfully</li>
    <li>[ ] Code adheres to project style and best practices</li>
    <li>[ ] Documentation updated to reflect changes (if applicable)</li>
    <li>[ ] Thorough testing completed, no regressions introduced</li>
</ul>

<p>By submitting this PR, you confirm that you've read these guidelines and your changes align with the project's contribution standards.</p>

</details>