# Correction to the final run's log: G-Mode was off

`local`. Written 2026-12-29, after the run. It corrects `2026-12-29-final-run-local.log`, which is kept as it was
written.

- **The log says:** "G-Mode: on, as the operator said before the run (WSL cannot read it)", 16 times, at the start and
  end of every job.
- **Correct:** G-Mode was **off** for the whole run. The operator corrected this after the run.
- **Why the log is wrong:** the line was fixed text in `scripts/final-run.sh`, taken from what the operator said
  beforehand. It was never a reading: nothing in WSL can read G-Mode, so this correction rests on the operator's word
  too.
- **Read from Windows, and not affected:** the "windows power" lines (power plan Balanced,
  `381b4222-f694-41f0-9685-ff5bb260df2e`; overlay on mains `ded574b5-45a0-4f42-8737-46345c09c238`), mains power,
  battery, free memory and load.

**Files it applies to:** every result of the run, `2026-12-29-*final*` in `results/raw/bench/` and
`results/raw/gc/`. Only the log mentions G-Mode; the headers of the other files do not. No number changes. The reports
describe the run as "G-Mode off, Balanced plan".
