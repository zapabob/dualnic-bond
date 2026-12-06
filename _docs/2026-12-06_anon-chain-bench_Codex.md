# 実装ログ: 匿名化ホップチェーン(ナップサック計画)+ ベンチマークツール

- 日付: 2026-12-06
- 実装AI: Codex
- 対象: `C:\Users\downl\dualnic-bond` (HEAD 25a9edc から作業)

## 概要

1. 上流プロキシホップ(SOCKS5 / HTTP CONNECT)を連結する匿名化モードを実装。
   候補ホップ群から **0/1 ナップサック計画**でホップ列を選択し、宛先からは出口ホップのIP、
   ISPからは最初のホップのみが見える構成にした。
2. 待ち受けのループバック強制、`/fetch` の認証情報転送禁止、`-fetch -`(stdin)、`-plan` を追加。
3. 市場調査(ローカルAI開発者狙い)に基づき、比較計測ツール `bench.ps1` と
   README の「どの条件で速くなるか」を追加。

## 背景・要求

- 依頼1: 「dualnic-bond は匿名化ツールではない。接続先とISPから匿名になるようにして」
- 依頼2: 「無料VPNをナップサック最適化問題でホップして」
- 市場調査(3体のサブエージェントで開発者市場・映像/現場・競合を分担、公開資料で照合):
  - 本命: Windows で大容量モデル(GGUF 等)を繰り返し取得するローカルAI・小規模開発チーム
  - 次点: 少人数映像制作(管理下の Range 対応配布元に限定)
  - 後回し: 現場/小規模事業所の回線切替(Speedify/Peplink と守備範囲が違う)
  - 差別化: 「2回線で速い」ではなく「普段は有線優先、大きい取得だけ分割」
  - 次の推奨: 5〜10環境で 最速単回線 / aria2 / dualnic-bond を同じ大容量ファイルで比較し、
    完了時間・SHA-256・途中切断成功率・一時ディスク量を記録、条件をREADMEに出す

## 前提・判断

- 匿名化の唯一の現実的な手法は「上流プロキシチェーン」。NIC バインド単体では宛先に出口IPが見える。
- 依存追加は行わない(サプライチェーンリスク回避)。SOCKS5/HTTP CONNECT クライアントは標準ライブラリで実装。
- 名前解決は必ず proxy 側: SOCKS5 は ATYP=3 ドメイン送信、HTTP CONNECT は CONNECT 行のホスト名。
  平文DNSはホスト外に出ない。
- **直接フォールバックはしない**: チェーンが全滅したらエラー。匿名性を保つため。
  ホップ内失敗のみ生存接頭(より短いチェーン)に縮退。
- ナップサック: 価値=`value`(プライバシ階級)、コスト=実測レイテンシ(未測定時は宣言 `weight`)。
  制約=`chain.maxHops`(既定3)と `chain.maxCostMs`(既定2500ms)。10ms バケットでDP、価値密度が
  低いホップをISP側(最初)、高いホップを出口(最後)に配置。
- ループバック第一ホップに対してはNICソースバインドをスキップ(ループバック到達不能回避)。
- ヘルスプローブは匿名化モードでは第一ホップへ向ける(経路上唯一のNIC依存経路のため)。
- 待ち受けはループバック以外を起動時エラーに(監査指摘どおり、認証なしのため)。
- `/fetch` は `Accept`/`Accept-Language` のみ転送する許可リスト方式に変更(Cookie/Authorization は転送しない)。
  これは匿名モードかどうかに関わらず適用。
- 市場調査は公開資料ベースの推論であり、市場規模・支払意思は未検証。README に数値を捏造しない。

## 変更対象ファイル

| ファイル | 種別 | 内容 |
|---|---|---|
| `upstream.go` | 新規 | ホップ定義・検証、SOCKS5(ユーザー/パスワード対応)/HTTP CONNECT ハンドシェイク、`bufferedConn`、ループバック判定 |
| `chain.go` | 新規 | `chain`(計画済みホップ列)、ネストダイヤル、縮退、ナップサック planner(`planChain`)、起動時計測(`measureCandidates`)、`buildChain`、順序付け |
| `main.go` | 変更 | config に `upstreamProxy`/`upstreams`/`chain` 追加、`requireLoopbackListen`、`newIface(cfg, ch)`、`dialBound` のチェーンルーティング、`/fetch` 許可リスト、`-plan`/`-fetch -` フラグ |
| `probe.go` | 変更 | `probeLoop(ctx, f, cfg, ch)`。匿名化モードでは第一ホップをプローブ対象に |
| `bench.ps1` | 新規 | 単回線/aria2/dualnic-bond 比較。所要時間・SHA-256・ピーク一時ディスク・途中切断回復を記録し Markdown+JSON 出力 |
| `README.md` | 変更 | 匿名化モード設計・設定例、`-plan`/`-fetch -`、ループバック強制、「どの条件で速くなるか」「他ツールとの違い」「計測手順」 |
| `config.example.json` | 変更 | `upstreamProxy`/`upstreams`/`chain` フィールド追加(既定は空=ダイレクト) |
| `.gitignore` | 変更 | `bench-results/` を追加(既存規則は保持) |
| `upstream_test.go`, `upstream_protocol_test.go`, `chain_test.go` | 新規 | フェイクSOCKS5/HTTP CONNECTプロキシを使うプロトコル・計画・統合テスト |
| `main_test.go` | 変更 | `newIface` シグネチャ変更への追従 |

## 実装詳細

### ダイヤル(chain.go)

```
dial(ctx, target, bindIP)
  for depth := len(hops); depth >= 1; depth-- {
      c, err := dialOnce(ctx, hops[:depth], target, bindIP)
      if err == nil { return c }
      // depth>1 なら警告して短いチェーンに縮退、depth==1 なら失敗(直接フォールバックなし)
  }
dialOnce: 第一ホップをダイヤル → hops[i-1].handshake(conn, hops[i].hostPort) → 最後のホップで target にハンドシェイク
```

### ナップサック(chain.go)

- `dp[i][k][w]` = アイテム i 以降・残りホップ k・残り予算 w(10msバケット)の最大価値
- 復元は take/skip 比較。正の価値のみ採用するため二重カウントなし
- 何も選べない場合は最も安い1ホップを返す(匿名性を維持するため直接に戻さない)

### 計測(chain.go)

- 起動時に各ホップへ2回TCP接続し最小RTTを記録(0ms でも計測済みとして1バケット扱い)

## 実行コマンド

```powershell
go build ./...
go vet ./...
gofmt -l .
go test -timeout 90s ./...
go build -o dualnic-bond.exe .
.\dualnic-bond.exe -config config.example.json -plan
.\bench.ps1 -Url <url> -Runs 2 -Scenario smoke -ProxyAddr 127.0.0.1:13228 -Interrupted
```

## テスト・検証結果

### 自動テスト(全てPASS)

- `go test ./...`: ok(全28テスト)
- `go vet ./...`: 指摘なし
- `gofmt -l .`: 成形済み(出力なし)
- `go test -race`: **未実施**(cgo無効のため。Windows/go1.27 で `-race requires cgo`。残留リスクに記載)

### テストで意図的に捕捉したバグ(いずれも修正済み)

1. HTTP CONNECT 応答のボディドレインでハング(CONNECT応答にボディは無く、トンネルは開いたままなので
   `ReadResponse` 後の `io.Copy` がEOF待ちで永久ブロック)→ ボディ読み取りを削除
2. `parseUpstream("http://:8080")` がホスト空で通過 → `SplitHostPort` の host 空を検査
3. ハンドシェイク失敗時に `conn`(nil)を `Close()` する nil pointer panic → 直前の conn を保持して閉じる
4. `maxHops <= 1` で最安ではなく最高価値を選ぶよう修正
5. スモーク用オリジンが単一スレッドHTTPサーバーで並列Range取得が詰まる(テスト環境側の原因)

### 実バイナリスモーク

- 2ホップSOCKS5チェーン(Pythonフォワーダー x2)経由で `curl -x` 取得 → HTTP 200、ログに
  `anonymity chain planned ... depth=2`
- 直接モード + `/fetch` 分割(40MB・Range対応オリジン) → HTTP 200、SHA-256 が単回線取得と一致
- `bench.ps1`  end-to-end → 全ラウンド ok、integrity=PASS(全手法SHA-256一致)、
  結果Markdown/JSON出力を確認

## 残留リスク

1. **`C:\Users\downl\_docs\prompts\CLAUDE-FABLE-5.md` が存在しない**(Downloads の intake コピーも無し)。
   AGENTS.md の実装開始前必須読込ファイルが欠落。ブロッカーとして記録。SOP/Skill(milspec, deepresearch)は適用済み。
2. 市場規模・支払意思・競合比較は公開資料ベースの推論で未検証。READMEの性能記述は計測条件の提示であって保証ではない。
3. 5〜10環境での `bench.ps1` 実測は未実施。aria2 は本機に未インストールのため aria2 経路は未 end-to-end 検証。
4. `-race` 未実施(上記)。並列は splitDownload のセグメント goroutine と計測 goroutine のみ。
5. `Measure-TempPeak` は250ms間隔のサンプリングで真のピークを捉え損じうる(概算)。
6. PowerShell 5.1 の `Set-Content -Encoding utf8` はBOM付き。PS7での再確認推奨。
7. Tor 利用時、セグメント/接続ごとに出口IPが変わり得るため、分割時の宛先側観測点は増える。
8. 平文DNSは Go/OS 既定解決のまま(ダイレクトモード時)。匿名化モードではproxy側解決のため漏れない。

## 次の推奨アクション

1. 5〜10環境で `bench.ps1` を実行し、README の判断表の下に実測結果を追記(同一ファイル・同一条件で)
2. aria2 を導入した環境で aria2 経路を検証
3. cgo を有効化できる環境で `-race` を再実行
4. `latency` 戦略(普段は有線優先)を既定にした設定テンプレートを追加するか検討
5. ループバック強制によりリモート運用の利便性が下がったため、SSHポート転送の手順をREADMEに明記
   (現状は一言のみ)
6. 市場・支払意思の検証(仮顧客インタビュー)は別タスクとして計画

## ライブ検証記録(Tor expert bundle 16.0.3・同日追記)

- 取得元: `https://dist.torproject.org/torbrowser/16.0.3/tor-expert-bundle-windows-x86_64-16.0.3.tar.gz`(公式)。sha256 は `sha256sums-signed-build.txt` の公式値と一致(b70cabe2…a9f1)。OpenPGP署名そのものの検証は未実施(信頼基点の公開鍵未持有のため)
- `tor.exe -f torrc`(SocksPort 127.0.0.1:9050, DataDirectory はtemp)で Bootstrapped 100%
- `upstreamProxy: socks5://127.0.0.1:9050` で起動 → `-plan` は `hop 1: 127.0.0.1:9050 (socks5) cost=0ms value=100`
- **出口IP検証**: direct=153.243.212.135(not using Tor) / dualnic-bond経由=185.243.218.232(configured to use Tor, Tor出口リレー)
- **kill switch 検証**: Tor停止後もプロセスは生存し、要求は HTTP 502 Bad Gateway(直接フォールバックなし)。ヘルスプローブが第一ホップを見て `iface degraded`
- **検出したバグ**: `verify-anon.ps1` の `Get-ExitIp` が `[string]$ViaProxy` で `$false` を文字列"False"として受けて真値化し、direct サンプルまでもプロキシ経路になっていた(live検証で発覚)。`[switch]` に修正し再検証で direct/proxy が正しく分離されたことを確認
- 教訓: PowerShellでboolを渡す引数は `[switch]` を使う。ライブ検証がないバグは単体テストに出ない

### 統合検証(-TorCheck)のlive結果(v0.4.3)

- `\verify-anon.ps1 -Samples 3 -TorCheck`: 出口IP比較と check.torproject.org 判定を1コマンド化
- 陽性: direct=153.243.212.135(not using Tor) / proxy=185.243.218.231(Tor出口, "configured to use Tor") → result OK, exit 0
- 陰性(ダイレクトモード): proxy出口=実IP 153.243.212.135 / 両Tor判定が陰性 → result FAIL, exit 1
- Tor停止時のkill switch(HTTP 502・直接フォールバックなし)は前記どおり再確認済み
- 退出IPはセッションごとに変動(同一RunScript内の3サンプルはサーキット再利用で同一)

### 実運用手順の通し実行(Tor Browser・v0.4.3時点)

- 導入手順どおり **Tor Browser 16.0.3**(公式dist・sha256検証済み 824eecb6...)を起動
- 実config.json(ethernet 192.168.1.4 / wifi2-rz616 192.168.1.7, latency)に
  `"upstreamProxy": "socks5://127.0.0.1:9150"` を1行追加 → `dualnic-bond.exe` 起動
  (listen は既存実インスタンス3128と競合しないよう 13528 に変更。実インスタンスは非操作)
- `.\verify-anon.ps1 -Samples 3 -TorCheck`: direct=153.243.212.135(not using Tor) /
  proxy=45.66.35.13(Tor出口, "configured to use Tor") → **result OK, exit 0**
- 運用ミスの記録: firefox後片付けで `ProcessName -eq 'firefox'` を含めたため、
  利用中の別Firefoxが起動していれば終了してしまった。以後は実行パスで限定する

### 高速かつ匿名の定量測(v0.4.3時点・docs/tor-vpn-operations.md に同じ値を記載)

同一ファイル(tor-0.4.9.18.tar.gz 11,189,519B)・Runs 2・全SHA-256一致:

| シナリオ | 手法 | 時間 | 備筆 |
|---|---|---|---|
| anon-tor-single | curl直通 | 2.2〜2.5s(≈4.8MB/s) | 匿名なし基準 |
| anon-tor-single | Tor・segments=1 | 9.4〜13.1s(≈0.9〜1.2MB/s) | 匿名の代償≈1/5 |
| anon-tor-split4 | Tor・segments=4 | 12.8〜13.1s | 分割で加速せず |
| direct-2nic-split4 | 2NIC・segments=4 | 0.9〜4.4s | 同一ルーターでは噪声内 |

- 結論: **Tor匿名は速度が約1/5、かつ /fetch 分割(並列Tor回路)でも合算帯域は上がらない**
  (ボトルネックはTor出口/クライアント側)。速度も要するならVPNホップ+分割構成
- 分割時のピーク一時ディスク ≈ ファイルサイズの2〜3倍(計測)。bench.ps1 の
  Measure-TempPeak は wildcard展開(-LiteralPath不可)とJob終了時return不可の
  2バグをライブ測中に発見・修正
- speed.cloudflare.com のテストURLは本環境では403(直通でも)のため、
  Range対応の公式distから同ファイルを使用

## リリース記録(同日追記)

- README を全面リライト(2モード構成・匿名化の仕組み・判断材料・設定リファレンス・開発手順に再編)
- コミット: `b0ce5eb` feat: anonymizing upstream hop chain with knapsack planning + benchmark tooling(13ファイル, +2468/-66)
- タグ: `v0.4.0`(注釈付き)。直前リリースは v0.3.0(= 25a9edc)
- プッシュ: `origin main`(25a9edc..b0ce5eb)、`origin v0.4.0`(新規) 完了
- 未追記ファイル: `dualnic-bond.exe~`(追跡済みバイナリバックアップ)は意図的にステージせず作業ツリーに残置
- .gitignore は既存規則を保持したまま `bench-results/` を追加