// 'errors003' messages (Indonesian): the API error codes added by 003 (agent-native deploy).
// Kept out of the core messages so the shared bundle does not grow (SC-007d, HANDOFF §6c.3);
// the pages that can show these errors (account/tokens, apps, app edit/env, new app) import this
// module. Until it is imported, translateError falls back to the honest generic
// "the server answered with status N" (never the raw key). namespaces.test.ts checks imports.
import { registerEnLoader, registerMessages } from "../registry";

export const idErrors003 = {
  "error.approval_required": "Aksi ini perlu persetujuan pemilik di panel.",
  "error.insufficient_scope": "Token API tidak punya izin untuk ini.",
  "error.token_expired": "Token API sudah kedaluwarsa. Buat token baru.",
  "error.idempotency_conflict": "Kunci permintaan yang sama sudah dipakai untuk permintaan lain atau yang belum selesai.",
  "error.proposal_not_owner": "Usulan ini milik token lain.",
  "error.proposal_not_approved": "Usulan belum disetujui.",
  "error.proposal_stale": "App berubah setelah usulan dibuat. Buat usulan baru.",
  "error.proposal_already_executed": "Usulan sudah dijalankan.",
  "error.proposal_expired": "Usulan sudah kedaluwarsa.",
  "error.reauth_required": "Masukkan kata sandi untuk mengonfirmasi persetujuan ini.",
  "error.rollback_target_invalid": "Versi ini tidak dapat dijadikan target rollback.",
  "error.staging_not_passed": "Rilis belum lolos staging.",
  "error.manifest_invalid": "Manifest tidak valid.",
  "error.secret_in_manifest": "Manifest memuat nilai secret; atur secret secara terpisah.",
  "error.unit_missing": "Unit service tidak ada di server.",
  "error.unit_unmanaged": "Unit service tidak dibuat oleh auto-deploy. Konversi dulu sebelum menerapkan.",
} as const;

registerMessages("id", idErrors003);
// English only when the English UI is needed (002 T072, FR-029).
registerEnLoader("errors003", () => import("../en/errors003").then((m) => m.enErrors003), idErrors003);
