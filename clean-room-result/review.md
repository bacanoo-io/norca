# Review of the run of 2026-12-19

The run of `summary.md` and `pairs.csv`:
- Norca `42631ca80` (main);
- base v1.6.5;
- BSL release v1.11.3;
- Dolos 2.10.0;
- threshold 0.4;
- `-Sets busl,bugfix`.

**Result.** The `busl` set has no candidate. The `bugfix` set has 10 pairs at
or above the threshold.

## bugfix: 10 pairs

| Norca commit and file | Similarity | Longest fragment | Verdict |
| --- | --- | --- | --- |
| 9 commits, `nomad/structs/structs.generated.go` | 0.406–0.573 | 163–433 | Generated code (`CLEAN_ROOM.md`) |
| `208180302` `command/var.go` | 0.480 | 18 | Rewritten in `42631ca80` |

### `208180302` `command/var.go`

The pair stays in the result while its commit is in the history of `main`.

Commit `208180302` fixed two rows of the public defect list in
`command/var.go`, each with a single line:
- the create time row of `norca var get` showed the modify time;
- an item value of a lone backslash made the parser index past its end.

Commit `42631ca80` replaced both lines with helpers of Norca's own and
replaced their tests with table tests. The behaviour is the same:
- `variableMetaRows` builds the header rows of a variable from a list of
  labels and timestamps;
- `cutEscapedAt` handles the escaped leading `@`.

The run flags no lines of `42631ca80`.
