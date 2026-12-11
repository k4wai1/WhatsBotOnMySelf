# Notas de la reescritura en Rust

Este documento resume el port completo de la versión Go (`cmd/bot`, `internal/*`)
al workspace Rust de `crates/`. Lo escribió Dicov como PR a k4wai1/WhatsBotOnMySelf.

## Equivalencia

| Go | Rust |
|---|---|
| `cmd/bot/main.go` | `crates/whatsbot-bot/src/main.rs` (binario `whatsbot`) |
| `internal/addons/*.go` | `crates/whatsbot-addons/src/*.rs` (un módulo por addon) |
| `internal/core` | `crates/whatsbot-core` (router, contexto, rutas) |
| `internal/config` | `whatsbot_core::config` + `assets/config.json` |
| `internal/store` | `whatsbot_core::store` (`baileys_store_cache.json`) |
| whatsmeow | `vendor/wa-rs*` (MIT) vía `whatsbot-transport-wa` |

## Compatibilidad conservada

- `assets/` del repo (fuentes, audios, imágenes, `config.json` con prefijos `,`, `!`, `/`).
- `.env` y `.env.example`: mismas claves; se añaden las de los addons nuevos
  (`NETCOM_PDP_*`, `CEDULA_*`, `WHISPER_MODEL`, alias `PAIR_PHONE`).
- Arranque WhatsApp por defecto (QR o `--pair <número>` / `PAIR_PHONE` /
  `WA_PAIR_PHONE`), igual que el Go. `WA_WEB=0` activa el modo consola de pruebas.
- Datos de runtime JSON (`mutes.json`, `reminders.json`/`recordatorios.json`,
  caché de contactos) con el mismo formato.

## Cambios deliberados

- **Sesión nueva**: `wa-rs` usa su propio formato de sesión SQLite
  (`session.db`). La sesión de whatsmeow no es reutilizable: hay que
  vincular de nuevo con QR o `--pair`.
- **`.sysinfo`**: Rust no tiene GC; informa RSS y `VmData` desde
  `/proc/self/status` en lugar del heap del runtime de Go.
- **Addons nuevos**: `.factn` (factibilidad de fibra por coordenadas) y
  `.cons` (deuda en portal de pagos, solo dueños).
- **Licencia**: se añade el fichero `LICENSE` GPL-3.0 (el repo declaraba
  GPL-3.0 en el README sin fichero de licencia).

## Verificación

- `cargo clippy --workspace --all-targets -- -D warnings`: limpio.
- `cargo test --workspace`: 942 tests en verde (860 addons + 57 core +
  17 transporte + 6 binario + 2 CLI).
- Binario release musl (`x86_64-unknown-linux-musl`, SQLite bundled,
  LTO fat + strip): ~30 MB; RSS en vivo ~15 MB en un VPS de 93 MB de RAM.
