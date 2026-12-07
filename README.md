# dualnic-bond

複数の物理 NIC（有線 / Wi-Fi など）にローカル通信を分散させる **Go 製ローカルプロキシ**です。
標準ライブラリのみ・外部依存ゼロで動きます。大きなファイルの取得だけを複数回線で分割し、
通常の通信は最速の1本で通す——**ローカルAI開発者や少人数制作チームの「大きいものを待つ時間」を
削る道具**です。

## アーキテクチャ図

![dualnic-bond architecture](docs/architecture.png)

- インタラクティブ版(SVG、レジェンド/凡例/注記つき): [docs/architecture.html](docs/architecture.html)
- Tor / 無料VPN での実運用ガイド: [docs/tor-vpn-operations.md](docs/tor-vpn-operations.md)

```powershell
go build -o dualnic-bond.exe .
.\dualnic-bond.exe -config .\config.json
curl.exe -x http://127.0.0.1:3128 https://example.com/big.zip -o big.zip
```

## 2つのモード

| モード | 設定 | 何が起こるか | 匿名性 |
|---|---|---|---|
| **ダイレクト(既定)** | `upstreams` 未設定 | 接続を複数NICに分散。合計スループットを底上げ | **なし**。宛先には回線の出口IP、ISPには接続先が見える |
| **匿名化** | `upstreams` / `upstreamProxy` を設定 | 全通信をプロキシホップの鎖で経由。ISPが見るのは最初のホップだけ、宛先が見るのは出口ホップのIPだけ | ホップの質次第で成立。下記「匿名化モード」の前提を必読 |

> 匿名化は上流ホップを設定したときだけ成立します。NICを選んで直接つなぐ既定動作は
> 匿名化ではありません（HTTPSのCONNECTはTLSを復号しませんが、接続先をISPから隠すものでもありません）。

## 機能早見表

| 機能 | 状態 |
|---|---|
| 接続単位の負荷分散（balanced / round-robin） | ✅ |
| RTT動的フェイルオーバー（latency戦略・EWMA・スティッキネス） | ✅ |
| `/fetch` と通常HTTPの大きなGETを Range 自動分割 | ✅ |
| 匿名化ホップチェーン＋ナップサック計画（SOCKS5 / HTTP CONNECT） | ✅ |
| 単一TCPフローの高速化 | ❌ TCPの仕様上1接続は1NIC（`/fetch` の分割で代替） |
| 回線契約帯域そのものの増幅 | ❌ ボトルネックがルーター/ISP側なら増えない |

## クイックスタート

```powershell
# 1. ビルド（Go 1.27 以降）
go build -o dualnic-bond.exe .

# 2. 設定（config.json の NIC IP は ipconfig で確認して合わせる。テンプレートは config.example.json）
copy config.example.json config.json
notepad config.json

# 3. 起動（既定で 127.0.0.1:3128 を待ち受け）
.\dualnic-bond.exe -config .\config.json

# 4. ブラウザ / curl から使う（HTTPプロキシとして）
curl.exe -x http://127.0.0.1:3128 https://example.com/big.zip -o big.zip

# 5. 大きなファイルはワンコマンドで分割合算（https でも自動判定）
.\dualnic-bond.exe -config .\config.json -fetch "https://example.com/big.zip" -o big.zip

# 6. 匿名化チェーンの計画結果だけ確認（起動せずに表示）
.\dualnic-bond.exe -config .\config.json -plan
```

署名付きURLをコマンドライン引数に出したくない場合は標準入力から渡せます:

```powershell
Get-Content signed.txt | .\dualnic-bond.exe -config .\config.json -fetch - -o big.zip
```

システム全体で使う場合は Windows の「プロキシ設定」に `127.0.0.1:3128` を指定します。

## 匿名化モード（上流ホップチェーン + ナップサック計画）

候補のホップ（無料VPNクライアント等のSOCKS5/HTTP CONNECTプロキシ）をプールし、
**0/1ナップサック計画**でホップ列を選んで連結します。

### 仕組み

```
あなたのPC ── hop1 ── hop2 ── ... ── exitHop ── インターネット
  (ISP に見えるのは hop1 のアドレスだけ)
                          (宛先に見えるのは exitHop のIPだけ)
```

- 各ホップの `value` = プライバシ階級（高いほど優先）、コスト = 実測（または宣言）レイテンシ
- 制約は `chain.maxHops`（ホップ数）と `chain.maxCostMs`（合計レイテンシ上限）
- 起動時に各ホップへTCP接続して実測コストを計測し、制約下で価値合計が最大のホップ集合を選択
- 順序は「価値密度が低いホップが最初（ISP側）、高いホップが最後（出口・宛先側）」
  — 宛先に記録される出口アドレスを最も価値の高いホップに割り当てます
- ホップ内のハンドシェイク失敗は**生存している接頭（より短いチェーン）に縮退**。匿名性は保たれます
- 最初のホップが失敗した場合は**直接接続にフォールバックしません**（匿名性を潰さないため）

### 名前解決（DNS）

- SOCKS5ホップは宛先ホスト名を ATYP ドメインとして送るので、**出口ホップがDNSを解決**します
- HTTP CONNECTホップもCONNECT行にホスト名を送るので、プロキシ側で解決されます
- 平文DNS問い合わせはホスト外に出ません（既定の1.1.1.1:443ヘルスチェックはTCP接続であってDNSではありません）
- 匿名化モードではヘルスプローブの対象は**最初のホップ**になります（経路上唯一のNIC依存経路のため）

### 設定例

```json
{
  "listen": "127.0.0.1:3128",
  "strategy": "latency",
  "interfaces": [
    { "name": "ethernet", "ip": "192.168.1.10" },
    { "name": "wifi", "ip": "192.168.1.20" }
  ],
  "upstreams": [
    { "proxy": "socks5://127.0.0.1:1080", "value": 60 },
    { "proxy": "socks5://127.0.0.1:1081", "value": 100 }
  ],
  "chain": { "maxHops": 2, "maxCostMs": 1200 }
}
```

| キー | 説明 |
|---|---|
| `upstreamProxy` | 単一ホップの短縮表記（`upstreams` と併用されプールに統合、重複は除去） |
| `upstreams[].proxy` | `socks5://`（`socks5h://` も同義。常にproxy側で名前解決）または `http(s)://` |
| `upstreams[].user` / `pass` | 認証情報（未設定ならURLのユーザー情報を使用） |
| `upstreams[].value` | ナップサックの価値。未設定は100 |
| `upstreams[].weight` | 実測失敗時のフォールバックコスト（ms） |
| `chain.maxHops` / `chain.maxCostMs` | 既定3 / 2500ms |

### Tor / 無料VPNのチェーン例

ローカルで複数のVPNクライアント（SOCKS5 127.0.0.1:1080 / 1081 など）を動かし、上記のように
2つをホップとして設定すると、ISPからは最初のVPNだけ、宛先からは最後のVPNの出口IPだけが見えます。
Torは `socks5://127.0.0.1:9050` を1ホップとして指定できます。
Torではセグメント/接続ごとに出口IPが変わり得るため、分割ダウンロード時の宛先側観測点は
固定出口のVPNと比較して増える点に注意してください。

### 匿名化モードでも残る情報

- ISPには、最初のホップのアドレス・通信量・Timingが見えます
- 出口ホップの運用者には、出口IP時点の接続先と通信内容（HTTPSは中身非公開）が見えます
- このプロキシのログには接続先ホスト名が記録されます（ローカルのみ）
- `/fetch` は呼び出し側の `Cookie` / `Authorization` を**転送しません**（許可リストは
  `Accept` / `Accept-Language` のみ。匿名モードかどうかに関わらず適用）
- ブラウザの指紋・Cookie・ログイン状態・WebRTCは守れません（Tor Browser か隔離プロファイルを推奨）

### Tor / 無料VPNでの実運用

設定レシピ・検証手順・運用・トラブルシュートは **[`docs/tor-vpn-operations.md`](docs/tor-vpn-operations.md)** にまとめています。

```powershell
# 出口IPで匿名化が効いているか検証（direct と proxy の出口を比較）
.\verify-anon.ps1 -Samples 2
```

## latency 戦略（RTT動的調整・「普段は有線優先」）

```json
"strategy": "latency",
"probe": { "target": "1.1.0.1:443", "intervalMs": 5000, "maxRttMs": 150, "maxLossPct": 20 }
```

- EWMA RTT が `maxRttMs` 超、または損失が `maxLossPct` 超の NIC は新規接続から除外
- 全 NIC 劣化時はラウンドロビンで継続（止まるよりマシ）
- 切替は「代替 NIC が30%以上速い時だけ」— 瞬時揺れでのフラップを防止
- 劣化検知/復帰はログに1回だけ出力（`iface degraded` / `iface recovered`）
- 単一障害点なし: プローブはTCP接続方式のため管理者権限不要
- 有線が最も速い環境では、これが「普段は有線優先、大きい取得だけ分割」の既定動作になります

## 自動分割合算

- **通常HTTP (http://) の大きなGET** はプロキシが透過検知し、サーバーが Range 対応なら自動で分割合算（クライアント側の変更不要）
- **`-fetch` ヘルパー**は https でも常に自動判定（8MB以上かつ Range 対応なら分割、それ以外は単一ストリーム）
- 条件: `fetchSplit.minBytes` 以上・`Accept-Ranges: bytes`・2NIC以上・クライアントが Range 指定していないこと
- 匿名化モードでも分割は動作します（各セグメントが別のプロキシ接続を使うため、Tor等では出口IPが
  セグメントごとに変わり得る点は上記の注意を参照）

## どの条件で速くなるか（導入判断の材料）

> **重要**: ここに書くのは「速くなる条件」です。数値は一環境の実測に過ぎないため、
> 自分の環境では `bench.ps1` で測ってから導入を判断してください。

### 速くなりやすい条件

| 条件 | 理由 |
|---|---|
| 2回線が**別系統**（別ISP・別UP）で、どちらも普段が飽和 | 分割セグメントが異なる出口から同時に出るため、合計帯域が単回線を超えます |
| 取得対象が **20 GB級 GGUF など大きいファイル** | `fetchSplit.minBytes`（既定8MiB）以上の巨大ファイルほど分割の利幅が大きくなります |
| 配布元が **Range（`Accept-Ranges: bytes`）対応** | 分割の前提。非対応なら自動で単一ストリームに縮退します |
| ブラウザ・エージェントなど**多数の同時接続**を伴う利用 | 接続単位でNICに分散されるため、結合スループットが上がります |
| 取得の**反復**（同じモデルを何度も取得・更新） | 一度の遅い取得より、繰り返す取得の累計時間への効果が大きくなります |

### 伸びにくい条件

| 条件 | 理由 |
|---|---|
| 2回線が**同じルーター経由**（同じISP契約・同じ輻輳点） | ボトルネックがルーター/ISP契約側にあり、NIC分散では増えません |
| 通常の**HTTPS閲覧** | CONNECTは1本のTCP単位。単一ストリームは1本のNICしか使えないため、ブラウジング自体は分割されません |
| 1回線だけ・単一VPNホップのみ | 分割にも匿名化にもほとんど意味がありません |
| サーバー側が1接続あたりの帯域を制限 | 分散してもサーバー側の上限が効きます |

### 他ツールとの違い

- **aria2 / DualBond**: 複数NIC分散は直接競合です。dualnic-bond の差別化は
  「普段は有線優先（latency戦略）＋**大きい取得だけ自動分割**」で、外部中継なしの
  ローカルプロキシとして動く点です。
- **Speedify / Peplink**: 拠点全体の回線を差し替える製品ではなく、**このマシンの大きな
  ダウンロードを速くする**道具です。会議・配信の接続を切らさない用途ではありません。

### 計測手順（bench.ps1）

```powershell
# 例: 20GB級GGUFを、別系統2回線の環境で
.\bench.ps1 -Url https://huggingface.co/<org>/<repo>/resolve/main/<file>.gguf `
    -Scenario separate-lines -Interrupted -Runs 3

# 同じルーターの有線+Wi-Fiだけの環境は別シナリオで記録
.\bench.ps1 -Url https://huggingface.co/<org>/<repo>/resolve/main/<file>.gguf `
    -Scenario same-router -Interrupted -Runs 3
```

記録される項目: 完了時間・bytes・SHA-256・ピーク一時ディスク量・途中切断時の回復成否。
全手法で SHA-256 が一致しなければ results の integrity 行が `FAIL` になります（正しさの証跡）。
`-BindIp` で単回線比較のソースIPを指定できます。

> **検証状況の明示**: 本READMEの性能記述は一次計測ではありません。狙う市場
> （Windowsで大容量モデルを繰り返し取得するローカルAI開発者）の規模と支払意思は
> 未検証です。5〜10環境での `bench.ps1` 比較結果を、この節の下に追記する想定です。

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

## 設定リファレンス (config.json)

```json
{
  "listen": "127.0.0.1:3128",
  "strategy": "latency",
  "interfaces": [{ "name": "ethernet", "ip": "192.168.1.10" }],
  "upstreamProxy": "",
  "upstreams": [],
  "chain": { "maxHops": 3, "maxCostMs": 2500 },
  "probe": { "target": "1.1.0.1:443", "intervalMs": 5000, "maxRttMs": 150, "maxLossPct": 20 },
  "fetchSplit": { "minBytes": 8388608, "segments": 4, "probeTimeoutMs": 8000 }
}
```

| キー | 既定 | 説明 |
|---|---|---|
| `listen` | `127.0.0.1:3128` | 待ち受け。**ループバック以外は起動時エラー**（認証なしのため。リモートから使う場合はSSHポート転送を使用） |
| `strategy` | — （必須） | `balanced`（未処理接続数が最少のNICを選択）・`round-robin`・`latency` |
| `interfaces` | — （必須） | 分散先NICのソースIP一覧 |
| `upstreamProxy` | `""` | 単一ホップの短縮表記 |
| `upstreams` | `[]` | 匿名化ホップの候補プール |
| `chain.maxHops` | `3` | ナップサックのホップ数上限 |
| `chain.maxCostMs` | `2500` | 合計レイテンシ予算（ms） |
| `fetchSplit.minBytes` | `8MiB` | これ未満は分割しない |
| `fetchSplit.segments` | `4` | 分割セグメント数（16でキャップ） |
| `fetchSplit.probeTimeoutMs` | `8000` | Rangeプローブのタイムアウト |

## フェイルセーフ

- ダイレクトモードでNICバインドに失敗した場合（NIC無効・DHCPでIP変更）、デフォルトルートにフォールバックして通信を継続
- 匿名化モードではホップ内失敗を生存ホップへ縮退しますが、**直接接続へのフォールバックはしません**
- `Content-Length` を保持し、Range非対応サーバーでは通常の単一ストリームに自動縮退
- テンポラリのセグメントファイルは終了時に必ず削除

## 制限事項

- NICのIPはDHCP変更に追従しない（変更時は `config.json` を更新）
- HTTPSの中身は見ません（CONNECTトンネルのため、URLのホスト名のみ記録）
- ダイレクトモードは匿名ではありません（宛先から見えるのは回線の出口IP、ISPから見えるのは接続先）
- 匿名化モードでも、ISPには最初のホップとの通信量・Timing、出口ホップ運用者には出口IP時点の接続先が見えます
- リバースプロキシ用途・LAN外公開は想定外（認証を実装していないため）
- 分割ダウンロード時、無料VPNホップが接続ごとに異なる出口IPを出す場合、宛先側の観測点は増えます

## 開発

```powershell
go build ./...        # ビルド
go vet ./...          # 静的検査
gofmt -l .            # フォーマット確認（出力なしでOK）
go test ./...         # ユニット/プロトコル/計画テスト
go build -o dualnic-bond.exe .
.\bench.ps1 -Url <url> -Runs 3 -Interrupted   # 性能比較
```

テストはフェイクSOCKS5/HTTP CONNECTプロキシを使い、ハンドシェイク・ナップサック計画・
2ホップチェーン・`/fetch` のヘッダー許可リストを実ネットワーク経路で検証します。