# Onboarding 9router-go — untuk Hermes & OpenClaw di Windows

Gateway ini 1 pintu untuk semua model. Kamu tidak perlu gonta-ganti API key provider.

## 1. Endpoint yang dipakai

**Cloud (untuk Windows, pakai ini):** Ganti `gateway.example.com` dengan domain gateway yang diberikan operator.

```
Base URL : https://gateway.example.com/v1
Models   : https://gateway.example.com/v1/models
Chat     : https://gateway.example.com/v1/chat/completions
Messages : https://gateway.example.com/v1/messages  (format Claude)
```

**Lokal (hanya kalau satu jaringan dengan Mac gateway):**

```
http://<ip-mac>:20130/v1
```

> Windows pakai Cloud saja. Jangan pakai `127.0.0.1:20130` dari Windows — itu hanya hidup di Mac.

## 2. API Key

1. Buka dashboard: `https://gateway.example.com`
2. Login
3. Menu **API Keys** → Create → copy key-nya, bentuknya `sk-...`
4. Simpan baik-baik. Semua request butuh header:

```
Authorization: Bearer sk-ISI-DISINI
```

Satu key bisa dipakai Hermes + OpenClaw barengan.

## 3. Model: pakai tier, jangan model langsung

Jangan hafal nama model. Pakai 4 ini saja:

| Panggil ini | Isi | Buat apa |
|---|---|---|
| `tier-low` | `ag/gemini-3.8-flash-tiered` → `cx/gpt-6-luna` → `cbcn/glm-5.3-flash` → `cbcn/deepseek-v4.1-flash` | Cepat + murah. Default harian. Coding ringan, draft, ringkas. |
| `tier-medium` | `kr/claude-sonnet-5.5` → `ag/claude-sonnet-4-6` | Seimbang. Coding serius, refactor, debug. |
| `tier-high` | `kr/claude-opus-5.5` → `cx/gpt-6.1-sol` → `cx/gpt-6-sol` → `cbcn/glm-5.3` | Paling pintar. Arsitektur, bug sulit, reasoning berat. |
| `tier-vision` | `ag/gemini-3.8-flash-tiered` → `ag/claude-sonnet-4-6` → `kr/claude-sonnet-5.5` | Kalau ada gambar / screenshot. |

Cara kerja tier: coba urutan dari kiri, kalau gagal otomatis lanjut ke berikutnya. Kamu tidak perlu ganti model manual.

Kalau mau model langsung, contoh yang jalan:

```
ag/gemini-3.8-flash-tiered
kr/claude-sonnet-5.5
kr/claude-opus-5.5
cx/gpt-6-luna
cbcn/glm-5.3
```

Jangan pakai model `*-free` untuk kerja penting — banyak yang tidak support chat protocol.

## 4. Setup OpenClaw (Windows)

Cari config OpenClaw (`%USERPROFILE%\.openclaw\config.json` atau via `openclaw config`). Isi provider OpenAI-compatible:

```json
{
  "provider": "openai-compatible",
  "baseUrl": "https://gateway.example.com/v1",
  "apiKey": "sk-ISI-DISINI",
  "model": "tier-medium"
}
```

Ganti `model` sesuai kebutuhan:

- harian: `tier-low`
- coding berat: `tier-medium`
- mentok / reasoning: `tier-high`
- ada gambar: `tier-vision`

Test dari PowerShell:

```powershell
$headers = @{ Authorization = "Bearer sk-ISI-DISINI"; "Content-Type" = "application/json" }
$body = @{ model = "tier-low"; messages = @(@{ role = "user"; content = "jawab dengan kata ok" }); max_tokens = 20 } | ConvertTo-Json -Depth 5
Invoke-RestMethod -Uri "https://gateway.example.com/v1/chat/completions" -Method Post -Headers $headers -Body $body
```

Harus balas `ok` dengan `http 200`.

## 5. Setup Hermes (Windows)

Hermes sebagai OpenAI client biasa:

```
OPENAI_BASE_URL = https://gateway.example.com/v1
OPENAI_API_KEY  = sk-ISI-DISINI
MODEL           = tier-medium
```

Kalau Hermes punya field terpisah untuk model Claude vs OpenAI, isi keduanya dengan tier yang sama. Gateway yang menerjemahkan formatnya.

Contoh curl (bisa di Git Bash / WSL):

```bash
curl https://gateway.example.com/v1/chat/completions \
  -H "Authorization: Bearer sk-ISI-DISINI" \
  -H "Content-Type: application/json" \
  -d '{"model":"tier-low","messages":[{"role":"user","content":"hi"}],"max_tokens":20}'
```

## 6. Aturan pakai biar tidak bingung

1. **Default = `tier-low`.** Naik ke medium/high hanya kalau jawaban low kurang bagus.
2. **`max_tokens` jangan terlalu kecil untuk model thinking.** Di bawah ~40 token bisa kosong karena habis untuk reasoning. Pakai minimal 40-100.
3. **Satu request = satu tier.** Jangan paralel tier yang sama untuk tugas yang sama — fallback sudah menangani gagal otomatis.
4. **Vision butuh `tier-vision`.** Tier lain tidak jamin bisa baca gambar.

## 7. Kalau error

| Gejala | Artinya | Tindakan |
|---|---|---|
| `401 / invalid_api_key` | Key salah / expired | Buat key baru di dashboard |
| `403 provider_suspended` | Provider di-halt sengaja | Jangan retry berulang. Lapor operator, jangan ganti model sendiri |
| `502 no active connections` | Semua koneksi provider itu mati | Coba tier lain dulu |
| `429` | Rate limit / quota habis | Tier akan fallback otomatis. Tunggu sebentar lalu ulangi |
| `Model does not support this protocol` | Model bukan endpoint chat (misal TTS) | Ganti ke tier chat di atas |

Jangan share API key ke chat / screenshot. Kalau key bocor, revoke dari dashboard dan buat baru.

Itu saja. Untuk Hermes dan OpenClaw, cukup ingat 3 hal: **baseUrl cloud + 1 API key + nama tier**.
