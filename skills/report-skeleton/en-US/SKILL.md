# Report Skeleton · English (en-US)

Editable skeleton for deterministic draft assembly; falls back to the Go default assembly if unreadable. Zero LLM; never rebuild reproduction steps.

<!-- skeleton:start -->
## Reproduction Evidence (Structured Fields)

> Reproduction steps come only from `findings.reproduction` (deterministic consumption; no LLM reconstruction). Models may supplement description / impact / remediation only; final review is human.

### Methodology
- Consume structured `steps` in order, keeping bounded previews of real request/response text.
- Per-step response preview ≤2000 B (retain the first proof segment); total report transcript ≤22000 B; model-name agnostic.
- Mark truncation explicitly; the structured fields and captured traffic remain the source of truth.

### Review Checklist (placeholder, for human sign-off)
- [ ] Step order, method, and path pattern match captured traffic
- [ ] Entry point, prerequisites, and proof notes are complete and reviewable
- [ ] Description / impact / remediation confirmed by a human, with no model-invented steps

{{reproduction_steps}}
<!-- skeleton:end -->
