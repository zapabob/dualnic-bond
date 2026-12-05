# dualnic-bond

Wi-Fi と有線など、複数の物理 NIC にローカル通信を分散させる Go 製ローカルプロキシです。
標準ライブラリのみを使用し、外部依存はありません。

## できること / できないこと

| 機能 | 説明 |
|---|---|
| 接続単位の負荷分散 | ブラウザやエージェントなど「多数の接続」を有線/Wi-Fi に振り分け、合計スループットを底上げ |
| **RTT動的フェイルオーバー（latency戦略）** | 各NICのTCP接続RTT/損失を5秒ごとにEWMA計測。劣化NICを自動で切り離し、回復したら自動復帰。フラップ防止のスティッキネス付き |
| `/fetch` による高速ダウンロード | 大きなファイルを HTTP Range 分割し、NIC ごとに別セグメントを同時取得して合流 |
| 単一 TCP フローの高速化 | ❌ TCP の仕様上、1 接続は 1 NIC のみ（/fetch 経由なら分割で高速化可能） |
| インターネット回線の上限超え | ❌ 両 NIC が同じルーター経由なら、ISP 契約帯域が上限 |

### latency 戦略（RTT動的調整）

```json
"strategy": "latency",
"probe": { "target": "1.1.1.1:443", "intervalMs": 5000, "maxRttMs": 150, "maxLossPct": 20 }
```

- EWMA RTT が `maxRttMs` 超、または損失が `maxLossPct` 超の NIC は新規接続から除外
- 全 NIC 劣化時はラウンドロビンで継続（止まるよりマシ）
- 切替は「代替 NIC が30%以上速い時だけ」— 瞬時揺れでのフラップを防止
- 劣化検知/復帰はログに1回だけ出力（`iface degraded` / `iface recovered`）
- 単一障害点なし: プローブはTCP接続方式のため管理者権限不要

## 使い方

```powershell
# 設定は config.json（NIC の IP は ipconfig で確認して合わせる）
go build -o dualnic-bond.exe .
.\dualnic-bond.exe -config .\config.json

# ブラウザ / curl から使う
curl.exe -x http://127.0.0.1:3128 https://speed.cloudflare.com/__down?bytes=50000000 -o NUL

# 大きなファイルは分割合算ダウンロード (/fetch)
curl.exe "http://127.0.0.1:3128/fetch?url=https%3A%2F%2Fexample.com%2Fbig.zip" -o big.zip

# ワンコマンド版（自動で分割合算、出力名はURLから自動決定）
.\dualnic-bond.exe -config .\config.json -fetch "https://example.com/big.zip" -o big.zip
```

## 自動分割合算

- **通常HTTP (http://) の大きなGET** はプロキシが透過検知し、サーバーが Range 対応なら自動で分割合算（クライアント側の変更不要）
- **`-fetch` ヘルパー**は https でも常に自動判定（8MB以上かつ Range 対応なら分割、それ以外は単一ストリーム）
- 条件: `fetchSplit.minBytes` 以上・`Accept-Ranges: bytes`・2NIC以上・クライアントが Range 指定していないこと

システム全体で使う場合は Windows の「プロキシ設定」に `127.0.0.1:3128` を指定します。

## 自動起動（ターミナル非表示）

スタートアップフォルダの `dualnic-bond-hidden.vbs`（wscript のウィンドウスタイル0）で
ログオン時に非表示で起動します。二重起動した場合はポート競合で後発プロセスが静かに
終了するため、常時1インスタンスだけが動きます。

```powershell
# 停止
Stop-Process -Name dualnic-bond
# 手動起動（非表示）
wscript.exe "$env:APPDATA\Microsoft\Windows\Start Menu\Programs\Startup\dualnic-bond-hidden.vbs"
```

## 設定 (config.json)

- `listen`: 待ち受けアドレス。**ループバック限定**を推奨（認証なしのため）
- `strategy`: `balanced`（未処理接続数が最少の NIC を選択）または `round-robin`
- `interfaces`: 分散先 NIC のソース IP 一覧
- `fetchSplit`: 分割ダウンロードの最小サイズ / セグメント数 / プローブタイムアウト

## フェイルセーフ

- NIC バインドに失敗した場合（NIC 無効・DHCP で IP 変更）、デフォルトルートにフォールバックして通信を継続
- `Content-Length` を保持し、Range 非対応サーバーでは通常の単一ストリームに自動縮退
- テンポラリのセグメントファイルは終了時に必ず削除

## 制限事項

- NIC の IP は DHCP 変更に追従しない（変更時は config.json を更新）
- HTTPS の中身は見ません（CONNECT トンネルのため、URL のホスト名のみ記録）
- リバースプロキシ用途・LAN 外公開は想定外（認証を実装していないため）
