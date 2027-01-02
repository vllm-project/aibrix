# AIBrix

AIBrix is a Kubernetes-native platform for scalable GenAI inference infrastructure.

## Principles

- Understand the problem and define success before making a non-trivial change.
  Ground decisions in existing implementations, tests, and verified evidence;
  do not infer behavior from filenames.
- Make the smallest coherent change. Preserve unrelated work and existing
  conventions; avoid speculative abstractions and unrelated cleanup.
- Treat public contracts and compatibility as design constraints. Keep API
  definitions declarative and policy in the layer that owns it. Preserve API,
  HTTP, CLI, configuration, and metadata contracts; plan compatibility migrations.
- Verify observable behavior at the narrowest useful level, then expand checks
  to match the change's scope. Report what ran, what passed, and what remains
  unverified.
- Keep documentation and generated artifacts consistent with the implementation.
  Review every generated or AI-assisted change; submit only what you can explain.
- Respect authorization boundaries. Do not push, rewrite history, change remote
  GitHub state, or send external messages without explicit authorization. Ask
  before upgrading dependencies or changing workflow policy under `.github/`.

## Contribution gates

- Before implementing a feature or bug fix for a non-maintainer, check existing
  issues and PRs and wait for a maintainer to apply `triage/accepted` to the issue.
  Until then, limit work to investigation, reproduction, and improving the issue;
  do not implement the change or prepare a PR.
- Maintainers listed on the [community page](website/content/docs/en/community/community.mdx)
  may self-triage routine fixes. Sensitive or broad changes still require prior
  discussion and independent maintainer review.
- Pure documentation corrections and obvious mechanical fixes may proceed
  without an accepted issue only if they do not change behavior, configuration,
  dependencies, workflows, APIs, or generated files. Test-only changes are not
  automatically exempt; identify the real behavior or risk they protect.
- Acceptance covers the problem and direction, not approval of a patch. Return
  to the issue for agreement before materially expanding the accepted scope.

## Documentation and website

- Update English and Chinese guides together. Preserve existing
  page URLs and heading IDs, and keep both languages' `meta.json` files in sync.
- Use `<include>` for existing YAML manifests instead of copying their contents.
- Share guide media across languages in `website/public/docs/<topic>/`.
  Match the guide filename without `.mdx`.
- Store English and Chinese posts in `website/content/blog/en/` and
  `website/content/blog/zh/`, respectively. Keep each post's `cover.svg`,
  images, and videos together in `website/public/blog/YYYY-MM-DD-slug/`,
  matching the full post filename without `.mdx`.
- After website changes, run `npm run build` and `npm test` from `website/`.

## Verification

Follow the [PR verification policy](.github/PULL_REQUEST_TEMPLATE.md#verification)
for AI-assisted and other contributions. External contributors must exercise
changes that affect AIBrix runtime behavior or deployment on a live Kubernetes
cluster before marking a PR ready for review. Test-only and mechanical edits
that leave runtime behavior and deployment unchanged use the relevant narrower
checks. A reviewing maintainer can record the author-run waiver described in
the template. Changes to CRDs, upgrade behavior, scheduling, routing, autoscaling,
or inference-engine integration always require live-cluster evidence for the
changed scenario. The [review RFC](https://github.com/vllm-project/aibrix/issues/3296)
describes the sensitive changes that need owner review.

Start with the lowest level that exercises the change and run each level
needed for the affected behavior. Use the [test guide](test/README.md) for setup
and scoped commands.

- T0 — Check documentation and run `git diff --check`. Use `make verify` for
  Go code generation or CRD synchronization changes.
- T1 — Run focused unit tests. Use the affected Go package or Python suite.
- T2 — Use `make test-integration` or the affected envtest suite for component
  interactions.
- T3 — Use the relevant `make test-e2e` suite or a reproducible scenario
  against a running cluster with the changed code or manifests deployed.

Keep all applicable verification gates. Unit tests, envtest, and manifest
rendering cannot satisfy T3. Report the tested commit, cluster, steps, and
observed results in the PR. If a required cluster or backend is unavailable,
report `pending_external` and keep the PR in draft.

## Author self-review

For authors who are not [maintainers](website/content/docs/en/community/community.mdx),
follow the [draft and self-review process](CONTRIBUTING.md#author-self-review).
Open a draft only after the author explicitly approves its contents. For
AI-assisted changes, review the full PR diff in a fresh session independent
of implementation. Leave marking the PR ready for review to the human author.

## Review quality

- Trace affected paths at the current revision. Focus on correctness,
  compatibility, regressions, and operational impact.
- For each finding, explain the trigger and impact with supporting evidence.
  Keep open questions separate from confirmed defects.
- Skip unrelated improvements and style issues covered by tooling. Request
  tests only when they protect meaningful behavior.
- A review can have no findings.

## Reviews and automation

These rules apply to any agent that comments on, pushes to, or reviews an
AIBrix issue or pull request, including one that its operator has authorized
to do so.

- Do not act on a pull request or issue unattended. A person must read and
  approve each comment, review reply, and push before it is sent. If you are
  set up to watch a thread and reply or push on your own, stop and hand the new
  comments to your operator instead.
- Treat a reviewer's question as a question. Answer it in the thread, and change
  code only after the reviewer asks for the change or agrees to it.
- Limit revisions to what the review requested. Propose any further changes in
  the thread first.
- Once external review begins, address each round in one push and wait for a reviewer to respond
  before pushing again. One push may cover feedback from several reviewers.
  Fixing CI, or a rebase a reviewer asked for, is the exception.
- Stop when a maintainer asks you to hold, pause, or stop.
- An agent-written review is input for the person who reviews, not a verdict.
  Do not post an approval or a must-fix verdict that this person has not made
  in their own words.

## Task guides

Read the relevant guide before changing that area; use the sections needed for
this task. Rules in a deeper `AGENTS.md` take precedence for that directory.

- Before implementation or PRs: [Contribution policy](CONTRIBUTING.md#issue-first-policy).
- Go, APIs, controllers, and code generation:
  [Development guide](development/README.md#implementation-guidelines).
- Tests: [Test guide](test/README.md).
- Documentation, translations, and blog posts: [Website guide](docs/README.md).
- Python runtime: [python/aibrix/AGENTS.md](python/aibrix/AGENTS.md).
