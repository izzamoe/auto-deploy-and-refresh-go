// 'audit' messages (Indonesian). Importing this module registers them (side effect), so a
// component that uses these keys must import it: namespaces.test.ts checks that.
import { registerEnLoader, registerMessages } from "../registry";

export const idAudit = {
  "audit.title": "Audit",
  "audit.subtitle": "Catatan permanen setiap perubahan dan penolakan: siapa, kapan, dari mana, dan hasilnya.",
  "audit.filter.app": "Aplikasi",
  "audit.filter.allApps": "Semua aplikasi",
  "audit.table": "Catatan audit, terbaru lebih dulu",
  "audit.col.at": "Waktu",
  "audit.col.actor": "Pelaku",
  "audit.col.event": "Peristiwa",
  "audit.col.target": "Aplikasi / sasaran",
  "audit.col.outcome": "Hasil",
  "audit.col.request": "ID permintaan",
  "audit.actor.session": "Sesi admin",
  "audit.actor.token": "Token API",
  "audit.actor.deploy_token": "Token deploy",
  "audit.actor.system": "Sistem",
  "audit.actor.anonymous": "Anonim",
  "audit.actor.agent": "Agen: {name}",
  "audit.outcome.ok": "Berhasil",
  "audit.outcome.denied": "Ditolak",
  "audit.outcome.failed": "Gagal",
  "audit.outcome.code": "Kode: {code}",
  "audit.loadMore": "Muat lebih banyak",
  "audit.end": "Tidak ada catatan lebih lama.",
  "audit.count": "{n} catatan ditampilkan",
  "audit.count.one": "{n} catatan ditampilkan",
  "audit.loadError": "Catatan audit tidak dapat dimuat.",
  "audit.empty.title": "Belum ada catatan audit",
  "audit.empty.body": "Perubahan konfigurasi, deploy, dan penolakan akses akan tercatat di sini.",
} as const;

registerMessages("id", idAudit);
// English only when the English UI is needed (002 T072, FR-029).
registerEnLoader("audit", () => import("../en/audit").then((m) => m.enAudit), idAudit);
