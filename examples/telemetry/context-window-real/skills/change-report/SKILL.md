---
name: change-report
description: Turn resolved incident notes into a concise change report describing what changed, why it changed, the rollout plan, and the rollback criteria.
---

# Change Report

Use this skill after an incident has been mitigated and the team wants a short
report that can be attached to a change request.

## Checklist

1. Summarize the trigger, detection path, and mitigation in at most three
   sentences.
2. List every configuration, deployment, or data change required by the fix.
3. State the rollout plan: environment order (staging before production),
   observation window, and the metric that proves the change worked.
4. State explicit rollback criteria and the exact rollback action.
5. Note open risks, follow-up tickets, and any dashboards that must be added.

## Output format

Return markdown with the headings **Summary**, **Changes**, **Rollout**,
**Rollback**, and **Open risks**. Prefer bullet points over paragraphs.
