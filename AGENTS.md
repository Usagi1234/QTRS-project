# AGENTS.md — QTRS

**Version:** 1.2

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

## Definition of Done

- Required files exist in the correct workspace locations
- Implementation meets acceptance criteria
- Relevant tests pass (when present)
- Reviewer review is complete
- Chief Analyst has delivered the final report
