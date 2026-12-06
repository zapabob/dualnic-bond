# Tor / 無料VPN での実運用ガイド

この文書は dualnic-bond を **匿名化モード**(上流ホップチェーン)で実運用するための手引書です。
匿名化は「出口IPを隠す」「ISPから接続先を隠す」ことまでを守備範囲とします。
**ブラウザの指紋・Cookie・ログイン状態・通信の相関は守れません。** その前提を必ず理解した上で使ってください。

---

## 0. 前提: 3者の見え方

```
あなた ── ISP ── hop1 ── hop2 ── ... ── exitHop ── 宛先
          │                    │
   ISP に見えるもの        exitHop 運用者に見えるもの
   ・hop1 のアドレス        ・出口IP時点の接続先
   ・通信量・Timing          ・通信内容(HTTPSは中身非公開)
```

| 構成 | ISPから見て | 宛先から見て | 備考 |
|---|---|---|---|
| **Tor 1ホップ** | Tor(入口)のアドレスだけ | Tor出口ノードのIP | 出口は接続ごとに変わりうる |
| **VPN 1ホップ** | VPNサーバーのアドレスだけ | VPN出口のIP | 運用者がログを持ちうる |
| **VPN × N チェーン** | 最初のVPNだけ | 最後のVPNの出口IP | 同じ運営会社のサーバは「別系統」ではない |
| **VPN → Tor** | VPNサーバーだけ | Tor出口IP | Torの入口をVPNが隠す構成 |

自由VPN/無料プロキシの運用者は **あなたのISPと同じ観測権限** を持ちます。
無料VPNはログ・流量制限・出口IPの共有(他の無料ユーザと共通IP)があり得ます。

---

## 1. 準備

### Tor を使う場合

| 形態 | SOCKS5 待ち受け | 設定値の例 |
|---|---|---|
| Tor Browser を起動した状態 | `127.0.0.1:9150` | `"upstreamProxy": "socks5://127.0.0.1:9150"` |
| Tor Expert Bundle(tor.exe 単体) | `127.0.0.1:9050` | `"upstreamProxy": "socks5://127.0.0.1:9050"` |

```powershell
# Tor Browser を起動(ブラウザだけでなくSOCKS5もListenします)してから
.\dualnic-bond.exe -config .\config.json -plan
```

### 無料VPNクライアントを使う場合

各クライアントがローカルに開くSOCKS5/HTTP CONNECTポートを確認します。

| 例 | 待ち受けの例 | 設定値の例 |
|---|---|---|
| クライアントA | `127.0.0.1:1080` | `{ "proxy": "socks5://127.0.0.1:1080", "value": 60 }` |
| クライアントB | `127.0.0.1:1081` | `{ "proxy": "socks5://127.0.0.1:1081", "value": 100 }` |

HTTP CONNECTタイプのプロキシは `"proxy": "http://127.0.0.1:8080"` のように指定します。
認証が必要なプロキシは `user` / `pass` を使うか、URLのユーザー情報
(`http://user:pass@host:port`)を使用してください。

---

## 2. 設定レシピ

### A. Tor 単一ホップ(最小・最も素直な匿名化)

```json
{
  "listen": "127.0.0.1:3128",
  "strategy": "latency",
  "interfaces": [{ "name": "lan", "ip": "192.168.1.10" }],
  "upstreamProxy": "socks5://127.0.0.1:9150",
  "fetchSplit": { "minBytes": 838860800000, "segments": 1, "probeTimeoutMs": 8000 }
}
```

- `minBytes` を実用上届かない巨大値にすると自動分割が発動しません(Tor出口IPの
  接続ごとの違いで相関点が増えるのを避けたい場合はこちらを推奨)
- `segments: 1` も分割無効化の意味を持ちます

### B. Tor + VPN の2ホップ(ISPにTor利用そのものを隠す)

```json
{
  "listen": "127.0.0.1:3128",
  "strategy": "latency",
  "interfaces": [{ "name": "lan", "ip": "192.168.1.10" }],
  "upstreams": [
    { "proxy": "socks5://127.0.0.1:1080", "value": 100 },
    { "proxy": "socks5://127.0.0.1:9150", "value": 60 }
  ],
  "chain": { "maxHops": 2, "maxCostMs": 4000 }
}
```

- 価値密度の高いホップ(VPN)が最初=ISP側、Torが出口側に並びます
  (順序は価値密度で自動決定。意図と逆なら `value` を入れ替えてください)
- 宛先から見えるのはTor出口IP、ISPから見えるのはVPNサーバーだけ

### C. 無料VPN × 2 チェーン

```json
{
  "listen": "127.0.0.1:3128",
  "strategy": "latency",
  "interfaces": [{ "name": "lan", "ip": "192.168.1.10" }],
  "upstreams": [
    { "proxy": "socks5://127.0.0.1:1080", "value": 60, "weight": 200 },
    { "proxy": "http://127.0.0.1:8080", "value": 100, "weight": 300 }
  ],
  "chain": { "maxHops": 2, "maxCostMs": 2000 }
}
```

- `weight` は起動時の実測が失敗したときのフォールバックコスト(ms)です
- 同じ運営会社のサーバーを2つ使っても「別系統」にはなりません(相関できます)

---

## 3. 検証(運用前に必ず)

### 3.1 計画の確認

```powershell
.\dualnic-bond.exe -config .\config.json -plan
# hop 1: 127.0.0.1:1080 (socks5) cost=42ms value=100
# hop 2: 127.0.0.1:9150 (socks5) cost=83ms value=60
```

- 全ての予定ホップが並び、実測コストが表示されることを確認します
- `chain: no usable hop` と出たら、ホップの待ち受けが起動していません

### 3.2 出口IPの比較

```powershell
.\verify-anon.ps1 -ProxyAddr 127.0.0.1:3128 -Samples 2
# direct  : 153.243.212.135
# proxy   : 198.51.100.23   (1回目)
# proxy   : 185.220.101.44  (2回目)
# result  : OK - proxy exit differs from direct
# note    : exit rotates per connection (Tor-like behavior)
```

- proxy の出口が **direct と異なる** こと。同じなら漏れ(設定ミスまたは未接続)
- Tor でも**連続サンプルが同じ出口になることは普通です**(サーキットは約10分
  再利用されます)。"同じ出口" だけでVPN-likeと判断せず、check.torproject.org で
   Tor判定の肯定応答を取るのが最も確実です
- ループバックだけの検査用チェーンでは両者が同じアドレスになります
  (出口がこのマシンなので)。警告はTor/VPN経路で確認してください

**Tor判定の正(check.torproject.org)**:

```powershell
# proxy経由。Torなら "Congratulations. This browser is configured to use Tor."
curl.exe -x http://127.0.0.1:3128 "https://check.torproject.org/"
# 比較用: proxyなし。Torでなければ "Sorry. You are not using Tor."
curl.exe "https://check.torproject.org/"
```

**1コマンドで両方を確認する(推奨)**:

```powershell
.\verify-anon.ps1 -Samples 3 -TorCheck
```

- 出口IP比較(direct vs proxy, 3サンプル)と check.torproject.org の判定(proxy経由/direct)を
  まとめて実施し、総合判定を `result: OK/FAIL` で返します(FAILは終了コード1)
- `-TorCheck` のTor判定は**ホップ種別による参考情報**です。Torホップなのに陰性なら
  設定不備のサイン、VPNホップだけなら陰性が正常です
- 途中切断の回復確認まで含めたい場合は `-Interrupted` と組み合わせてください
  (bench.ps1 の `/fetch` 向け、CONNECT経路の確認は本スクリプト)

**live 検証で確認済みの実測値(このPC・Tor expert bundle 16.0.3・v0.4.2時点)**:

### 陽性(Torホップ設定時・**実運用手順の通し実行で確認**)

導入手順どおり、Tor Browser 16.0.3(公式・sha256検証済み)を起動し、
`config.json` に `upstreamProxy: socks5://127.0.0.1:9150` を1行追加した状態で
`dualnic-bond.exe` を起動 → `.\verify-anon.ps1 -Samples 3 -TorCheck`:

```
direct ip      : 153.243.212.135
proxy ip #1-3  : 45.66.35.13        (Tor出口リレー)
tor check (direct) : Sorry. You are not using Tor.
tor check (proxy)  : Congratulations. This browser is configured to use Tor.
result         : OK
```

- Tor Browser 使用時も Tor expert bundle 使用時も同じ手順でOKになることを確認済み
- 出口IPはセッションごとに変わります(実行例: 185.243.218.231 / 45.66.35.13)

### 陰性(upstream未設定=ダイレクトモード時の漏れ検出)

```
direct ip      : 153.243.212.135
proxy ip #1-2  : 153.243.212.135   (proxy出口=実IP)
tor check (direct) : Sorry. You are not using Tor.
tor check (proxy)  : Sorry. You are not using Tor.
result         : FAIL   (exit 1)
```

- Tor出口IPはセッションごとに変わります(実行例: 185.243.218.231 / 45.66.35.13)
- 最初のホップ(Tor)を停止すると、proxy経由の要求は **HTTP 502 Bad Gateway** になり
  直接経路にはフォールバックしません(意図的な kill switch)。同時にヘルスプローブが
  第一ホップに向くため `iface degraded` が記録されます

### 3.3 DNS漏れの確認

```powershell
# プロキシ経由でDNS漏れ検査サイトを開く
curl.exe -x http://127.0.0.1:3128 https://www.dnsleaktest.com
```

匿名化モードでは名前解決は出口ホップで行われるため、通常のDNSサーバーは
一覧に出ないはずです。自宅ISPのDNSサーバーが出たら設定を確認してください
(`upstreams` が空でダイレクトモードになっていないか)。

### 3.4 アプリ側の漏れ

- **WebRTC** はプロキシを通しません。ブラウザ拡張で無効化するか、Tor Browser を使ってください
- 通常ブラウザの UA・Cookie・ログイン状態は匿名性を損ないます。匿名用途は
  Tor Browser か隔離プロファイルを推奨します
- OS/ブラウザの自動更新やテレメトリは別経路で出ていく場合があります

---

## 4. 高速かつ匿名(速度との両立)

匿名化は「出口をVPN/Torに委ねる」ことなので、速度の上限はホップ側に移ります。
速度を落とさずに匿名性を採るための選択肢を載せます。

| 構成 | 速度 | 匿名性 | 向く場面 |
|---|---|---|---|
| ダイレクト(既定) | 最速(2NIC分割) | なし | 速度優先。住所・資格が許す取得 |
| **VPN 1ホップ + `/fetch`分割** | 中〜高(VPN出口の帯域) | 中(VPN運用者を信頼する) | **両立の第一候補**。20GB級GGUFの反復取得 |
| Tor 1ホップ + `/fetch`分割 | 低(Tor出口は数MB/s級) | 高 | 匿名性優先。大容量には不向き |
| 複数NIC + 非ループバック第一ホップ | NIC分散が第一ホップまで効く | 中 | 第一ホップがLAN/リモートアドレスの場合 |

### 速度を稼ぐポイント(匿名化モードでも有効)

- **`/fetch` の Range 分割は匿名モードでも動作します**。各セグメントが別のプロキシ接続を
  使うため、Torでも**並列回線で合算帯域**が乗ります(Torは回路ごとに独立)
- ただし Tor は「セグメントごとに出口IPが変わる」ため、宛先側には複数の出口IPから
  取得している形跡が残ります。匿名性を最上限に取りたいなら `segments: 1`
  (`fetchSplit.minBytes` を極大)で単一接続にしてください
- VPNホップなら出口が安定するため、分割しても宛先から見える出口は1つです
- **第一ホップがループバックでない場合**(LAN上のSOCKS5等)、NICごとのソースバインドが
  第一ホップへの接続に効き、2回線の合算が第一ホップまで効きます
  (`strategy: latency` で普段は最速NIC、大きい取得だけ分割)

### トレードオフの決め方

1. 速度最優先 → ダイレクトモード(upstream 未設定)
2. 匿名も欲しくて容量も大きい → **VPN 1ホップ + `/fetch` 既定(minBytes 8MiB, segments 4)**
3. 匿名性を最大に → **Tor 1ホップ + segments 1**(分割しない)

### 実測値の記録(このPC・Tor・v0.4.3時点)

`bench.ps1` 実測(同一ファイル tor-0.4.9.18.tar.gz 11,189,519B・dist.torproject.org・
Runs 2・全手法SHA-256一致 integrity PASS):

| シナリオ | 手法 | 所要時間 | 換算 | 備考 |
|---|---|---|---|---|
| anon-tor-single | curl(直通) | 2.2〜2.5s | ≈4.8MB/s | 匿名なしの基準 |
| anon-tor-single | dualnic-bond(Tor・segments=1) | 9.4〜13.1s | ≈0.9〜1.2MB/s | 匿名の代償≈1/5 |
| anon-tor-split4 | dualnic-bond(Tor・segments=4) | 12.8〜13.1s | ≈0.9MB/s | **分割で加速せず** |
| direct-2nic-split4 | curl(直通) | 2.9〜3.6s | ≈3〜4MB/s | ─ |
| direct-2nic-split4 | dualnic-bond(2NIC・segments=4) | 0.9〜4.4s | 2.5〜12.7MB/s | 噪声大・同一ルーターでは安定利得なし |

- **Tor 匿名では速度が約1/5**。しかも `/fetch` の4分割(並列Tor回路)でも
  合算帯域は上がりませんでした(出口/クライアント側がボトルネック)
- 2NIC(同一ルーターの有線+Wi-Fi)でも `/fetch` 分割の利得は噪声内
  (README「同じルーター経由は伸びにくい」と一致)
- 分割時のピーク一時ディスクは **ファイルサイズの約2〜3倍**
  (セグメント一時ファイル+出力ファイル)
- 注意: 直近の同一URL再取得はOSキャッシュの影響を受けるため、ラウンドが
  進むと偏益が出ます。結論は複数シナリオの傾向として読んでください
- **速度も欲しい場合は Tor ではなく VPN ホップ**にし、`/fetch` 分割で
  VPN出口の帯域までNIC合算を効かせる構成が現実的な解です

## 5. 運用(デイリー)

| 項目 | 内容 |
|---|---|
| 起動 | `.\dualnic-bond.exe -config .\config.json`(スタートアップVBSで自動化可) |
| 停止 | `Stop-Process -Name dualnic-bond` |
| 状態確認 | `-plan`(ホップと実測コスト)/ ログの `anonymity chain planned` 行 |
| hop1 ダウン時 | **通信が止まります(意図的な kill switch)**。直接フォールバックはしません。hop1の再起動で復帰 |
| hop2 以降ダウン時 | 生存ホップだけの短いチェーンに自動縮退(ログに警告) |
| VPNサーバー変更 | `upstreams` のアドレスを更新し `-plan` で再確認 |
| 分割の是非 | 匿名性優先なら `fetchSplit.minBytes` を大きく/`segments: 1`。/fetchの分割は出口IPが接続ごとに変わる環境では相関点が増えます |

## 6. トラブルシュート

| 症状 | 原因と対処 |
|---|---|
| `chain: no usable hop` | ホップが Listen していない/ファイアウォール。VPNクライアントやTorを起動して `-plan` を再実行 |
| `no direct fallback in anonymity mode` | hop1 が落ちている。意図的な停止。復旧は hop1 |
| 出口IPが direct と同一 | `upstreams`/`upstreamProxy` が空(ダイレクトモード)か、プロキシ未接続。`-plan` で `no upstreams configured` が出ていないか確認 |
| サイトが極端に遅い | Tor出口の帯域/無料VPNの速度上限。`chain.maxCostMs` を見直すかホップを変更 |
| `/fetch` が401/403 | 署名付きURLの期限切れ、または `/fetch` がCookie/Authorizationを転送しない設計(/fetchの節を参照)。認証が必要な取得はブラウザか `-fetch` ではなく素のHTTPクライアントで直接 |
| IPv6サイトが繋がらない | ホップ側のIPv6対応状況依存。回避策は現状なし |

## 7. 設計上の注意(コードレベル)

- SOCKS5ホップは宛先ホスト名を **ATYP ドメイン** で送るので、出口ホップがDNSを解決します
- 平文DNS問い合わせはホスト外に出ません(1.1.1.1:443 のヘルスチェックはTCP接続でDNSではありません)
- ヘルスプローブは匿名化モードでは **hop1のアドレス** に向きます(NIC経路の実効性を見るため)
- `/fetch` は `Accept` / `Accept-Language` のみ転送します(Cookie・Authorizationは転送しません)
- 待ち受けはループバック以外を拒否します(認証なしのため)