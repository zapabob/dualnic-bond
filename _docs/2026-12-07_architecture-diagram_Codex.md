# 2026-12-07 アーキテクチャ図(画像化)_Codex

## 概要

`dualnic-bond` の構成を、実装から読み取ったアーキテクチャ図(HTML + PNG)として画像化した。

成果物:

| ファイル | サイズ |
|---|---|
| `docs/architecture.html` (インタラクティブ、SVG 内包) | 22,055 B |
| `docs/architecture.png` (静的画像) | 268,507 B |

`README.md` 冒頭に PNG 埋込 + HTML へのリンクを追加(+7行)。

## 背景・要求

ユーザー要求: 「二つのリポジトリの画像化」(free-vpn と対)

- 既存 README の ASCII アートは冗長で、speed モードと anonymity モードの
  関係(特に「チェーン失敗時もISP直結へフォールバックしない」保証)が読者に伝わりにくい。
- コードから実構成を抽出した図で、匿名性保証の経路と速度最適化経路を
  视觉的に分離して提示する。

## 前提・判断

### 適用SOP / Skill

- `SOP-Common-MILSPECLLMOps-Engineering-Standard.md`
- `SOP-Implementation-Start-Gate.md`
- `SOP-Skill-Selection.md`
- `SOP-Application-Development.md`
- Skill: `architecture-diagram` / `browser`

### ブロッカー(記録)

`C:\Users\downl\_docs\prompts\CLAUDE-FABLE-5.md` は存在しない(`Test-Path` = False、
Downloads 側にも無い)。AGENTS.md の要求どおり実装を一時停止し、
PC ベースライン + SOP + skill(より厳格側)のみで続行した。

### 判断

- 既存 `docs/tor-vpn-operations.md` / `README.md` の内容は変更せず、図は補完として追加。
- コード変更・依存追加・スキーマ変更なし。
- README は **UTF-16LE**。編集後も先頭4バイト `FF FE 23 00` を確認し、BOM 保持。
- 実測していない事項(Tailscale NIC 実測、5〜10環境bench)は図の
  「検証状況 / 残留リスク」カードに「未実施」と明記。

## 変更対象ファイル

```
README.md                        (+7行)  図の掲載
docs/architecture.html           新規
docs/architecture.png            新規
_docs/2026-12-07_architecture-diagram_Codex.md  本ログ(新規)
```

## 実装詳細

### 図の構成

1. **Local clients** (curl / browser / AI agent → 127.0.0.1:3128)
   → `requireLoopbackListen` により loopback 以外への bind は起動時に拒否される点を明示。
2. **proxy.ServeHTTP** (main.go): CONNECT トンネル、absolute-form plain HTTP、
   `GET /fetch?url=` の3入口。hop-by-hop ヘッダーは除去。
3. **pick() strategy**: balanced(最小 inflight)/ round-robin / latency(EWMA RTT + sticky)。
   degraded NIC は選択対象から除外、countingConn がバイト数を計測。
4. **chain planner** (chain.go): knapsack DP。maxHops / maxCostMs の予算内で
   privacy tier(value)の総和を最大化。exit は densest ホップ。
   **direct fallback 禁止**を赤破線 + 注記で明示。
5. **upstream pool** (upstream.go): socks5 / socks5h / http(s) CONNECT。
   socks5h は名前解決をプロキシ側で行う(DNS漏れ対策)。
   Tor Browser (:9150 / :1080)、free-vpn クライアント(loopback)。
6. **probeLoop** (probe.go): NIC 毎 TCP connect プローブ、EWMA RTT/loss、
   チェーンモードでは第1ホップを測定(実際に通る経路だけを測る)。
7. **iface**: NIC 毎 http.Transport + LocalAddr バインド。
   ethernet / wifi / tailscale(100.91.183.75)の3枚を例示。
8. **/fetch Range split**: minBytes ゲート、segments 数、セグメント毎に別 NIC へ分散、
   plain HTTP 応答も自動 split 判定、ヘッダー許可リスト(Authorization 非転送)。
9. **Internet**: 出口IPが接続毎にローテーション、ISPには第1ホップしか見えない。
10. **Tooling 行**: `verify-anon.ps1`, `bench.ps1`, `docs/tor-vpn-operations.md`, CLI 表面。

### 意味色マッピング

cyan=入口/トランスポート、emerald=選択/ヘルス、rose=匿名性保証、
amber=上流/運用ドキュメント、violet=高速化、slate=外部。

## 実行コマンド

```powershell
rg "^func |^type |^var |^const " chain.go upstream.go probe.go main.go
rg "^#|^##" docs/tor-vpn-operations.md
rg "param|function" bench.ps1 verify-anon.ps1
# 描画 + PNG 書き出し
browser.tabs.open(path=docs/architecture.html); browser.screenshot(fullPage: true, format: png, maxWidth: 1600)
# 幾何検証
browser.evaluate: 各 <text>.getBBox() が viewBox を超えないこと
```

## テスト・検証結果

| 検証 | 結果 |
|---|---|
| HTML 描画 | ブラウザで実際に描画確認(スクリーンショット取得済) |
| テキスト境界検査 | `outOfBounds: []` / `count: 0` |
| 重なり修正 | 1件検出 → 修正済み(下述) |
| PNG 書き出し | 268,507 B を `docs/architecture.png` に配置 |
| README エンコーディング | `FF FE 23 00`(UTF-16LE BOM)保持を確認 |
| コード変更 | なし → `go test ./...` の影響なし |

### 検出した重なりと修正内容

- direct-fallback の破線が `/fetch Range split` ボックス(x 590-790, y 410-594)を貫通。
  → 経路を「x=558 の縦廊 → y=614 の水平廊 → Internet ボックス上端へ」に迂回。
- exit-hop 線が probeLoop ボックスと Internet ボックスに挟まれて到達不能。
  → probe ボックスの右外周(x=1182)を経由する経路に変更し、ラベルを縦書きに回転。
- `pick(iface)` ラベルが proxy ボックス内に重なっていた → y=385(ボックス間)へ移動。

再検証: `outOfBounds = 0`、スクリーンショットで目視確認済み。

## 残留リスク

- **FABLE プロンプト欠落**: 正本 `C:\Users\downl\_docs\prompts\CLAUDE-FABLE-5.md` が存在しない。
  同ファイルの復旧(或は再配置)まで、SOP 準拠は「PC ベースライン+SOP+skill のみ」による。
- 図は静的スナップショット。実装変更に追従しない。
- 図中「tailscale 100.91.183.75」の NIC 記載は**構成例**であり、
  この NIC を 2枚目 NIC として束ねた**実測は未実施**。
- exit-IP ローテーションの記述は Tor 等の上流の性質であり、
  実測値は `docs/tor-vpn-operations.md` の記録に基づく。
- PNG は Chromium のフォント描画に依存(HTML は Google Fonts から取得、
  オフラインでは等幅フォントへフォールバック)。

## 次の推奨アクション

1. `C:\Users\downl\_docs\prompts\CLAUDE-FABLE-5.md` を再配置し、欠落を解消する。
2. Tailscale NIC を 2枚目 NIC として実測し、bench-results に記録する。
3. 5〜10 環境での bench 実測(foil 型のトーナメント整備)を完了する。
4. 実装変更時に図を再生成・更新する。
