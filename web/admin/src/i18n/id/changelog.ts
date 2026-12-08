// 'changelog' messages (Indonesian). Importing this module registers them (side effect), so a
// component that uses these keys must import it: namespaces.test.ts checks that.
import { registerEnLoader, registerMessages } from "../registry";

export const idChangelog = {
  "changelog.title": "Change logs",
  "changelog.subtitle": "Riwayat rilis auto-deploy, versi terbaru lebih dulu. Isinya tertanam di biner yang berjalan.",
  "changelog.installed": "Terpasang",
  "changelog.unreleased": "Belum dirilis",
  "changelog.type.Added": "Ditambahkan",
  "changelog.type.Changed": "Diubah",
  "changelog.type.Fixed": "Diperbaiki",
  "changelog.type.Security": "Keamanan",
  "changelog.loadMore": "Muat lebih banyak",
  "changelog.end": "Tidak ada rilis yang lebih lama.",
  "changelog.count": "{n} rilis ditampilkan",
  "changelog.count.one": "{n} rilis ditampilkan",
  "changelog.loadError": "Catatan rilis tidak dapat dimuat.",
  "changelog.empty.title": "Belum ada catatan rilis",
  "changelog.empty.body": "Berkas catatan rilis di biner ini kosong.",
} as const;

registerMessages("id", idChangelog);
// English only when the English UI is needed (002 T072, FR-029).
registerEnLoader("changelog", () => import("../en/changelog").then((m) => m.enChangelog), idChangelog);
