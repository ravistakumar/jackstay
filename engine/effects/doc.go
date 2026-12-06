// Package effects is the engine's effect executor: it performs a run's git
// effects with package gitws and stores gate material in the blob store.
// The daemon builds one with New and hands it to engine.Open as
// Options.Effects.
//
// The engine calls Do once per effect.requested it has no outcome for, and
// again after a restart, so every effect reconciles first:
//
//   - worktree creates the run's worktree and branch at the pinned base
//     (gitws.EnsureWorktree), or finds them made. Result: path, sha.
//   - commit stages everything in the worktree and commits it with the
//     Jackstay-Run, -Stage, -Effect and -Journal trailers (gitws.Commit).
//     Jackstay-Journal is the hash of the effect's latest effect.requested
//     record; a commit made under any earlier request of the same effect is
//     found and reported reconciled instead of being made again. Result:
//     sha, and empty when the tree was clean.
//   - gate_material builds a manifest, stores it and reports its digest.
//     Result: digest, manifest.
//   - gate_check runs after an approval, before the gate stage succeeds: the
//     run branch must still be at the head the gate showed and the worktree
//     must hold nothing more (gitws.CheckGate), or it fails as
//     workspace_diverged. It changes nothing, so it needs no reconcile.
//     Result: sha, the branch tip.
//
// Failures: a workspace that is not where the harness left it fails with
// "workspace_diverged: ..." and a locked worktree with an error naming
// `git worktree unlock <path>`, neither retryable. git busy on index.lock,
// and a cancelled context, are retryable. A git older than 2.40, an unknown
// effect kind, and every other error are not.
//
// # Manifest format (version 1)
//
// The manifest is UTF-8 JSON with no insignificant whitespace, object keys
// in sorted order at every level, no HTML escaping, and exactly one
// trailing LF. It is stored as an application/json blob, and the gate's
// subject digest is the lowercase hex SHA-256 of these bytes (so it equals
// the blob's sha256). The same inputs give the same bytes, so a gate
// material effect repeated after a crash reconciles to the same digest.
//
//	{"artifacts":{},
//	 "base":"<full sha>",
//	 "diff":{"behind":0,"conflicts":false,
//	         "numstat":[{"added":1,"binary":false,"deleted":0,"old_path":"<renamed from>","path":"<path>"}],
//	         "patch":{"sha256":"<hex>","size":123,"type":"text/x-diff"}},
//	 "head":"<full sha>",
//	 "missing":["<artifact>"],
//	 "results":{"verify":{"attempt":"verify.2.a1","code":0,"stdout":{"sha256":"<hex>","size":45}}},
//	 "v":1}
//
// (shown wrapped; the stored form is one line). diff is present only when
// the gate's show list names "diff"; old_path only for a renamed or copied
// file; stdout only when the attempt stored its output; missing only when
// the show list names artifacts an agent stage produces that were never
// written (shown as not written, rather than failing the material). Every blob the
// manifest cites by this package (the patch) is stored before the manifest
// is. artifacts names the artifacts the show list names, at their latest
// version; each blob must be intact, or the material fails. behind and
// conflicts are zero because M1 gives no base ref.
package effects
