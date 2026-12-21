---
name: incident-triage
description: Triage a production incident from customer symptoms, logs, and CRM context, then produce prioritized troubleshooting steps and a customer-facing summary.
---

# Incident Triage

Use this skill whenever a customer reports a production problem that needs a
structured root-cause hypothesis and a prioritized action list.

## Workflow

1. **Collect facts first.** Call the knowledge base search tool for known
   issues, then the CRM lookup tool for the customer's plan and recent tickets,
   then the log bundle tool when operational evidence is required. Never guess
   customer data from memory.
2. **Classify the symptom.** Map the reported behaviour to one of these
   buckets: authentication, session state, frontend rendering, infrastructure,
   data consistency, billing, or unknown.
3. **Rank hypotheses.** For each hypothesis state the supporting evidence, the
   confidence (high / medium / low), and the cheapest next check that would
   confirm or reject it.
4. **Mitigation before root cause.** Recommend a temporary workaround that
   restores service first, then the permanent fix that should be tracked.
5. **Escalation rules.** Escalate to the on-call engineer immediately when the
   impact is multi-tenant, when data loss is suspected, or when the customer is
   on an enterprise plan and the outage lasts longer than fifteen minutes.

## Output format

Produce a short markdown report with these sections:

- **Impact**: who is affected and how severe it is.
- **Evidence**: bullet points quoting tool results verbatim where possible.
- **Hypotheses**: ranked list with confidence and next check.
- **Mitigation**: concrete steps the customer or support can run now.
- **Follow-up**: ticket priority, owner, and monitoring to add.

Keep the language concise and avoid marketing tone. When writing to the
customer, hide internal tool names and internal service hostnames.
