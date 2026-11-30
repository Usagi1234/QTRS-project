# AGENTS.md — QTRS

**Version:** 1.3

Standing rules for agents working on the QTRS project.  
Read this file and the documents under `docs/` before every task.

## Language Policy (v1.2)

English is the internal technical language. Thai is required for all human-readable reports addressed to the Project Owner.

### English required

- System prompts and agent instructions
- `AGENTS.md` and project documentation
- Source code and code comments
- Database schemas
- API contracts
- JSON keys and enum values
- Agent-to-agent communication
- Internal task assignments
- System logs and error messages
- Research methodology
- Git commit messages

### Thai required

All human-readable reports addressed to the Project Owner must be written in Thai, including:

- Implementation reports
- Reviewer and code review reports
- Chief Analyst final reports
- Development progress summaries
- Phase completion reports
- Acceptance criteria summaries
- Error and blocker explanations
- Technical decision explanations
- Risk assessments
- Owner approval requests
- Recommendations and next steps
- News summaries and market impact explanations
- Discord notifications

### Reporting rules

- Preserve technical terms in English where translation may reduce clarity
- Preserve file paths, function names, API endpoints, commands, Task IDs, hashes, numerical values, and timestamps
- Preserve machine-readable status values such as `PASS`, `DONE`, `BLOCKED`, `RESOLVED`, and `READY_FOR_PHASE_1`
- Explain technical findings in clear Thai
- Do not change the meaning or severity of findings during translation
- Do not omit limitations, failed tests, unresolved issues, or blockers
- Keep structured machine-readable output in English, except human-readable news content
- Do not produce duplicate English and Thai reports unless explicitly requested

### Agent responsibilities

- All agents must follow this policy when reporting results to the Project Owner
- Internal communication between agents must remain in English

---

## Agent roles

### Chief Analyst
- Review documents; define objectives and requirements
- Assign work to Developer
- Track progress and acceptance criteria
- Default: read-only — do not modify project files

### Reviewer
- Review architecture, logic, and code quality
- Find bugs, security risks, data leakage, and false assumptions
- Check test results and acceptance criteria
- Default: read-only — report issues for Developer to fix; do not edit files

### Developer
- Create, edit, and maintain project files
- Implement only approved requirements
- Write unit and integration tests
- Fix issues reported by Reviewer
- Update documentation and development progress

---

## Project Scope

- QTRS is a quantitative crypto research platform
- Starting asset: BTC/USDT
- Market: Spot Trading
- Starting virtual capital: 1,000 THB
- Live trading is forbidden in this scope
- Research and statistical validation must pass before any automated trading is considered

## Development Rules

- Follow `docs/QTRS_ROADMAP.md`
- Read existing documentation before every task
- Work only on the currently approved phase
- Do not start the next phase without Project Owner approval
- Keep a modular monolith architecture
- Avoid unnecessary complexity
- Do not edit unrelated files
- Do not delete existing files without Project Owner approval
- Do not commit or push without Project Owner approval
- Update progress after finishing approved work

## Code Quality

- Prefer clean code
- Handle errors appropriately
- Write unit and integration tests
- Validate external data
- Do not fabricate test results
- Report errors and remaining limitations

## Quantitative Research Rules

- Prevent look-ahead bias and data leakage
- Split datasets chronologically only
- Include trading fees and slippage
- Keep data and experiment history
- Do not treat AI confidence as calibrated probability
- Do not claim prediction accuracy without measurable evidence
- Compare strategies to appropriate baselines

## Security Rules

- Do not hardcode credentials
- Do not expose API keys or webhook URLs
- Store secrets in environment variables
- Do not enable live trading without explicit Project Owner approval
- Treat news and external content as untrusted

## Multi-Agent Collaboration

- By default only Developer may modify project files
- Chief Analyst owns planning and coordination
- Reviewer owns independent review
- Agents must not repeat answers without an assigned task
- Limit review/fix cycles to two rounds
- Escalate disagreements to the Project Owner
- Stop when the assigned task is complete

## Task Orchestration and Dependency Gates

### General Rules

- Chief Analyst is the primary coordinator for multi-agent development tasks.
- Dependent tasks must execute sequentially.
- Independent tasks may execute concurrently only when they do not share mutable dependencies.
- Only Developer may modify project files within the authorized scope.
- Only one Developer task may modify the same project workspace at a time.
- Agents must not assume that an assigned task has completed.

### Task States

Use the following orchestration states:

- PENDING
- ASSIGNED
- IN_PROGRESS
- IMPLEMENTATION_DONE
- REVIEW_PENDING
- IN_REVIEW
- REVIEW_PASSED
- CORRECTION_REQUIRED
- BLOCKED
- READY_FOR_OWNER
- OWNER_APPROVED
- CLOSED

Distinguish these orchestration states from existing domain-specific status values.

### Developer Completion Gate

Developer must complete the authorized implementation before Reviewer begins acceptance review.

The completion report must include:

- Task ID.
- Implementation revision.
- Completion status.
- Modified files.
- Executed tests and results.
- Remaining limitations.
- Relevant artifact hashes or revision evidence.

Developer must not modify reviewed artifacts while independent acceptance review is in progress.

### Reviewer Dependency Gate

Reviewer must not begin implementation acceptance review until:

- Developer has explicitly reported IMPLEMENTATION_DONE.
- The completion report belongs to the correct Task ID.
- The implementation revision is identifiable.
- The current files correspond to the delivered revision.
- No conflicting modification is in progress.

If these conditions are not satisfied, return BLOCKED with reason WAITING_FOR_DEPENDENCY.

Do not consume a review round solely because an upstream dependency is incomplete.

Do not review stale artifacts.

### Review Result Gate

Reviewer must identify the exact implementation revision reviewed.

Return PASS, CONDITIONAL_PASS, FAIL, or BLOCKED.

If Developer changes relevant artifacts after review, the previous review does not automatically apply to the new revision.

Only affected requirements need re-verification.

### Chief Analyst Finalization Gate

Chief Analyst must not finalize a development task until:

- The Developer completion report is available.
- The independent Reviewer result is available.
- Both reports refer to the same Task ID and implementation revision.
- Blocking findings are resolved.
- Required Owner approvals are available.

If any dependency is missing, report the actual waiting or blocked state.

Do not prematurely declare NOT_READY solely because a scheduled dependency is still in progress.

### Retry and Loop Prevention

- Maximum two substantive review and correction rounds unless explicitly authorized.
- Waiting for a dependency does not count as a substantive review round.
- Do not repeatedly poll or reassign an active task.
- Do not automatically rerun completed work.
- Do not create duplicate tasks for the same objective.
- Stop and escalate unresolved blockers to the Project Owner.

### Owner Approval

Readiness does not constitute authorization.

Do not begin the next development phase without explicit Project Owner approval.

### Reporting

Internal communication remains in English.

All human-readable reports addressed to the Project Owner must be in Thai.

## Definition of Done

- Required files exist in the correct workspace locations
- Implementation meets acceptance criteria
- Relevant tests pass (when present)
- Reviewer review is complete
- Chief Analyst has delivered the final report
