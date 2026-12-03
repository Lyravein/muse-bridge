# muse-bridge Chrome Extension (MV3)

Extension ini otomatis membaca cookie sesi `muse.ai` yang sedang login di Chrome PC dan mengirimkannya ke gateway `muse-bridge` di Termux.

## Transport Aman

Extension menolak URL `http://` selain loopback (`127.0.0.1` / `localhost`) agar cookie akun dan `X-Admin-Key` tidak dikirim lewat jaringan Wi-Fi atau LAN tanpa enkripsi. Gunakan salah satu cara berikut:

1. **Tailscale Serve HTTPS**: jalankan `tailscale serve --bg http://127.0.0.1:18610` di Termux, lalu isi `https://<node-anda>.ts.net`.
2. **TLS Lokal / Reverse Proxy HTTPS**: set `MUSE_TLS_CERT` + `MUSE_TLS_KEY` di gateway, lalu isi `https://...`.
3. **Tunnel Loopback (`ssh -L` atau `adb forward`)**: jalankan `adb forward tcp:18610 tcp:18610` atau `ssh -N -L 18610:127.0.0.1:18610 ...`, lalu isi `http://127.0.0.1:18610`.

## Cara Pasang

1. Unduh dan ekstrak `muse-bridge-extension.zip` dari Dashboard tab Tester & Extension.
2. Buka `chrome://extensions`, aktifkan **Developer mode**.
3. Klik **Load unpacked** dan pilih folder hasil ekstrak.
