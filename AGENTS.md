# immich-amazon-sync

Headless, one-way backup service: `Immich (read only) -> durable SQLite queue -> aphotos SDK -> Amazon Photos`. Never imports Rainforest internals or shares its data; media deletion is not implemented. Implementation baseline: [docs/spec.md](docs/spec.md).

- Run `mise run gate` before every push (`hk.pkl` enforces this on `pre-push`).
- Standards baseline: `thedavidweng/home` (`docs/standards.md`).
- Local adapters: [domain](docs/agents/domain.md) · [issue tracker](docs/agents/issue-tracker.md) · [triage labels](docs/agents/triage-labels.md) · [glossary](GLOSSARY.md).
