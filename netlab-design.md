# NetLab — Codex向け実装設計書

- 状態: 初版 / 実装前仕様
- プロジェクト名: NetLab（仮称）
- 対象: Linux向け独立型ネットワークエミュレータ・監視ツール

## 1. 目的・スコープ

LinuxのTraffic ControlをWebUIから安全に操作し、NIC単位の通信品質制御、リアルタイム監視、実験記録・統計出力を統合する。既存の研究システムや外部サービスには依存しない。評価対象に直接導入するEndpoint Modeと、評価対象間に透過的に挿入するInline Bridge Modeを初期正式リリースの必須機能とする。Router Mode、分散管理、高度なeBPF解析は将来拡張とする。

非目標: 独自のユーザー空間パケット転送、TCPプロキシ、任意シェル実行、ハードウェア速度の保証、既存ネットワーク設定の無条件上書き。

## 2. 技術スタック

| 層 | 技術 |
|---|---|
| Backend | Go、net/http、REST JSON、WebSocket |
| Kernel操作 | github.com/vishvananda/netlink、必要に応じてiproute2の構造化ラッパー |
| Frontend | React + TypeScript + Vite + Mantine |
| UI | @mantine/core、hooks、form、notifications、modals、Tabler Icons |
| グラフ | @mantine/charts（Recharts）、高頻度描画は計測後に代替検討 |
| 状態管理 | TanStack Query + ローカルReact state |
| 永続化 | SQLite（WAL、単一ライター、migration） |
| 配布 | Go embedでSPAを内包、systemd、Linux amd64/arm64 |
| 設定 | YAML、厳密なスキーマ検証 |

依存バージョンは実装時の互換性のある安定版を選択し、go.mod/go.sumとpackage-lock.jsonに固定する。特定の未確認バージョンを前提にしない。Node.jsはビルド時のみ必要。SQLiteドライバはCGO不要の選択肢を優先し、ARM64を含むビルドで確認する。

## 3. アーキテクチャ

```mermaid
flowchart TD
 UI[React / Mantine] -->|HTTPS REST / WebSocket| API[非特権 Go Web API]
 API --> DB[(SQLite)]
 API -->|Unix domain socket| AG[特権 Go Agent]
 AG --> NL[Netlink / kernel counters]
 NL --> K[Linux tc / bridge / IFB]
 K --> NIC[Physical / virtual NICs]
 AG --> M[Metrics / event stream]
 M --> API
```

Web APIとAgentを別プロセスにする。パケット転送はLinuxカーネルのみが担当する。Web API再起動で既存の確定済みTC設定を消去しない。Agentは未確定の変更に対する復旧タイマーを独立管理する。単一ホスト運用を初期対象とする。APIとAgentの役割を混同しない。

## 4. 動作モード

### 4.1 Endpoint Mode

```text
Application / Host A
        |
 NIC A: egress qdisc / ingress -> IFB
        |
     Network -> Host B
```

任意の許可済みNICを選択し、TX/EgressとRX/Ingressを独立制御する。RXは対象NICのingress/clsactにmirred redirectを設け、専用IFBのegressにqdiscを適用する。NICごとに一意のIFB、管理用handle、filter priorityを割り当てる。既存ingress filter、XDP、qdiscとの競合を調べ、未知の構成は変更しない。

### 4.2 Inline Bridge Mode

```text
Host A <-- NIC A -- [Linux bridge] -- NIC B --> Host B
                           |
                  別NICでWeb管理（論理的に独立）

A -> B: NIC Bのegress qdisc
B -> A: NIC Aのegress qdisc
```

L2透過中継。評価対象のIPアドレス、OS、アプリ変更を原則不要とする。データポート2本と管理用ポート1本を推奨する。データポートにIPアドレスを設定せず、ブリッジにも管理IPを持たせない構成を初期標準とする。既存ルート、IP、master、VLAN、管理接続を持つポートは既定で拒否。物理Ethernetまたは検証用vethを初期対象とし、無線STA、bond、VLAN trunkの保証は対象外。STP設定を明示し、初期版は専用のループのない2ポート構成に限定する。ブリッジの所有権を記録する。管理ポートをbridgeに参加させない。

モード変更は明示的操作とし、稼働中の実験を停止してから行う。既存管理外設定を取り込む機能は初期版対象外。転送性能はNIC、CPU、パケットサイズ、オフロード等に依存し、中継機の障害時に通信が維持される保証はない。

## 5. 機能要件

### 5.1 NIC管理
- 一覧・詳細: ifindex、名前、MAC、種類、MTU、リンク状態、アドレス、master、速度（取得できる場合）、RX/TXカウンタ。
- NIC名とifindexの再照合を変更直前に行う。再起動や交換で同一性が確認できないNICには自動適用しない。
- ループバック、管理用NIC、既定経路や管理接続に関連するNICを保護する。管理NICは設定ファイルで明示する。推定だけで安全と判断しない。
- 外部の設定変更を検出し、desired stateとobserved stateの差異を表示する。

### 5.2 Traffic Control

初期版はNIC単位のnetem。高度なHTB/TBF/flower等は後続で追加する。

| 項目 | API単位 | 初期検証条件 |
|---|---|---|
| delay | ms | 0以上、上限は設定で制限 |
| jitter | ms | 0以上、delayとの組合せを検証 |
| loss | % | 0〜100、有限値 |
| duplicate | % | 0〜100、有限値 |
| corrupt | % | 0〜100、有限値 |
| reorder | % | 0〜100、delay > 0が必要 |
| rate | bit/s | nullは無制限、正整数 |
| limit | packets | 正整数、上限を設定で制限 |

相関、分布、loss model、seedは後続または対応能力が確認できた場合のみ提供。未対応の設定を黙って無視しない。UIは値・単位・適用方向・対象ポート・既存状態・実際に適用された状態を明示する。プレビューにコマンド相当の説明を表示しても、自由入力されたコマンドは実行しない。

バッファ推奨値: B = rate_bps × delay_ms / 8000 [bytes]。片方向10 Gbit/s、100 msなら125 MB。パケット数の目安はB / 想定パケットサイズを切り上げ、安全余裕を加える。実際のskb数、メモリ使用量、GSO/GRO、バーストとは異なるため保証値ではない。100% lossや極端な設定には警告を出す。設定変更によるキュー破棄やカウンタリセットを記録する。

### 5.3 設定変更トランザクション

1. 対象の同一性、保護ポート、所有権、revision、kernel capability、既存qdisc/class/filterを確認。
2. 設定差分・リスク・復旧可能性を含む短寿命のplanを生成。
3. Agentが対象ロックを取得し、現状態を再確認、復旧手順を永続化してから適用。
4. 各操作の結果を照合。部分失敗時は自分の変更のみ逆順で復旧。
5. 未確定状態を返し、既定30秒以内の明示的confirmで確定。期限切れ・cancelは復旧。
6. 復旧失敗時はdegradedに遷移し、新たな変更を停止。操作履歴と手動復旧情報を表示。

Netlinkの複数操作は原子的ではない。初期版は復旧手順を検証済みの構成だけ変更し、未知のカスタムqdiscをJSONスナップショットから完全復元できると仮定しない。管理外のqdiscを勝手に削除しない。Agentは期限付き状態を再起動時に照合し、未確定の変更を復旧する。外部変更を検出したら無条件上書きせず停止する。

### 5.4 リアルタイム監視

既定1秒サンプリング、設定可能範囲0.25〜10秒（負荷試験で調整）。単一collectorから複数WebSocket購読者へ配信し、接続数に比例してkernel pollingを増やさない。

| 指標 | ソース | 注意 |
|---|---|---|
| RX/TX bytes、packets、errors、drops | rtnetlink/link stats | 64bit累積値 |
| RX/TX bps、pps | カウンタ差分 / 実経過秒 | monotonic clock、リセット検出 |
| qdisc drops、overlimits、backlog、qlen、requeues | rtnetlink / tc -s -j | qdiscごとの差、意図的損失と溢れを完全分離できない場合あり |
| CPU、コア別CPU、softirq、memory | /proc | 中継装置の負荷 |
| NIC固有ドロップ、link speed | ethtool等 | 未対応ならnull |
| ローカルTCP接続、RTT、再送 | inet_diag / ss | Endpointのみ、NICとの対応不明ならホスト指標扱い |
| フロー別通信量 | AF_PACKET/libpcap等 | opt-in、上位N、取得損失を表示 |
| Inline TCP RTT、再送推定 | パケット観測 | 後続実装、推定値と明記 |

累積bytesはJSONで10進文字列として送りJSの整数精度を保持。bps等の派生値はnumber。欠測はnull、ゼロ埋めしない。NIC再生成やカウンタ減少時は該当区間を欠測扱い。全指標に時刻と対象ID、可能ならsource/qualityを付与。重複計上を避けるためInlineのフローは入力側のみ観測する。パケットペイロードは通常収集・保存しない。キャプチャは明示的な開始操作、時間・容量制限を必要とする。UDPとTCPを区別する。

### 5.5 統計・実験記録

実験セッションにUUID、名称、開始終了UTC、単調時計に基づく経過時間、対象NIC/モード、設定履歴、ソフトウェア・kernel・NIC情報を記録する。開始/停止、過去セッション参照、期間指定、CSV/JSON出力。設定投入イベントと測定値を同じ時系列に整列する。平均、最小、最大、標準偏差（母標準偏差）、p50/p95/p99（nearest-rank）、有効サンプル数、欠測数。間隔が異なるbpsの平均は有効区間の総byte差分/総経過時間を別途提供する。パーセンタイルは観測サンプルの分布であってパケット遅延の分布ではない。実測RTTはactive probeまたは対応する観測ソースの値だけ使用し、設定delayを実測値として扱わない。

### 5.6 シナリオ実行

YAMLとWebUIから作成・編集・検証・実行・中断。相対時刻順に設定を適用する。複数方向・複数NICを扱うが適用は厳密な同時ではないため実時刻と遅れを記録する。初期版では同一対象に複数の実験/シナリオを並行実行しない。手動操作との競合は409。設定はパッチではなく対象ごとの完全なdesired profileとして扱う。イベント失敗で停止し、開始時の状態へ復旧する。WebUI切断だけでは実行を止めない。API/Agent障害時の実行中断と復旧の責任はAgent側で保持する設計とする。無期限シナリオは初期版対象外。

```yaml
schema_version: 1
name: wan-degradation
mode: inline_bridge
duration_ms: 60000
sampling_interval_ms: 1000
restore_on_finish: true
events:
  - at_ms: 0
    target: a_to_b
    profile: {delay_ms: 20, jitter_ms: 0, loss_pct: 0, duplicate_pct: 0, corrupt_pct: 0, reorder_pct: 0, rate_bps: null, limit_packets: 20000}
  - at_ms: 30000
    target: a_to_b
    profile: {delay_ms: 100, jitter_ms: 10, loss_pct: 1, duplicate_pct: 0, corrupt_pct: 0, reorder_pct: 0, rate_bps: 100000000, limit_packets: 20000}
```

上記は設定例。実行前に対象・上限・復旧可能性を検証する。YAMLの未知フィールドはエラー。任意コードやシェルを含めない。

## 6. WebUI仕様

Mantine AppShell、Navbar、Header、ScrollArea、Card、Tabs、Table、NumberInput、Slider、Switch、Select、Modal、Alert、Notifications、Skeleton、Badgeを利用する。MantineProviderでライト/ダーク切替。ネットワーク状態と設定値・実測値を明確に区別。UIはデスクトップ優先でレスポンシブ対応。初期表示は日本語、内部識別子とAPIは英語、翻訳辞書を分離する。

| ページ | 主要内容 |
|---|---|
| Dashboard | モード、リンク状態、RX/TXグラフ、警告、実験状態 |
| Interfaces | NIC一覧、詳細、保護状態、使用中のbridge/IFB |
| Traffic Control | 方向別設定フォーム、plan差分、適用・確認・復旧 |
| Topology | Endpoint/Inline構成、ポート割当、A→B/B→A方向表示 |
| Live Monitor | bps/pps、qdisc、CPU、フロー、表示期間 |
| Experiments | 開始停止、履歴、統計表、CSV/JSON |
| Scenarios | イベント表、タイムライン、YAML入出力、実行状態 |
| Settings | 管理NIC、収集周期、保存期間、認証・監査 |

グラフは最新300点を初期保持し、表示窓を変更可能とする。描画更新は既定1秒、負荷が大きい場合は間引き、バックプレッシャーを適用する。WS切断時にはstale表示、指数バックオフで再接続、再同期する。実値の確認まで成功通知を出さない。危険な操作は確認モーダル、確定期限カウントダウン、復旧ボタンを提供する。

## 7. REST API（v1）

全て /api/v1 配下。読み取りと変更を分離。変更APIは認証・CSRF保護・権限確認必須。操作ID、revision、対象IDを使用する。

| Method | Path | 用途 |
|---|---|---|
| GET | /health | Web/Agent状態（詳細は認証後） |
| GET | /capabilities | kernel/driver対応状況 |
| GET | /interfaces | NIC一覧 |
| GET | /interfaces/{id} | NIC詳細 |
| GET | /topology | 現在のモード、ポート割当 |
| GET | /tc/{id} | desired/observed TC設定 |
| POST | /plans | TCまたはtopology変更のdry run |
| POST | /plans/{id}/apply | plan適用 |
| GET | /operations/{id} | 状態・確定期限 |
| POST | /operations/{id}/confirm | 確定 |
| POST | /operations/{id}/rollback | 復旧 |
| GET | /metrics | 期間・対象・指標別時系列 |
| GET | /stream | WebSocket upgrade |
| GET, POST | /experiments | 一覧・開始 |
| GET | /experiments/{id} | 詳細・統計 |
| POST | /experiments/{id}/stop | 停止 |
| GET | /experiments/{id}/export?format=csv | 出力 |
| GET, POST | /scenarios | 一覧・作成 |
| GET, PUT, DELETE | /scenarios/{id} | 参照・編集・削除 |
| POST | /scenarios/{id}/runs | 実行 |
| GET | /runs/{id} | 状態 |
| POST | /runs/{id}/stop | 中断・復旧 |
| GET | /audit | 操作履歴 |

例: POST /plans

```json
{
  "kind": "tc_update",
  "expected_revision": 12,
  "target": {"interface_id": "nic-uuid", "direction": "egress"},
  "profile": {
    "delay_ms": 100, "jitter_ms": 10, "loss_pct": 1,
    "duplicate_pct": 0, "corrupt_pct": 0, "reorder_pct": 0,
    "rate_bps": 100000000, "limit_packets": 20000
  }
}
```

TC無効化、bridge作成・解除、モード切替も型付きplanとして定義する。APIの完全なOpenAPI 3.1仕様を実装と同時に作成する。applyの再送はIdempotency-Keyで重複実行防止。planは短寿命・単回利用、ユーザーとrevisionに紐付ける。エラー形式: `{"error":{"code":"REVISION_CONFLICT","message":"...","request_id":"..."}}`。400不正入力、401未認証、403禁止、404なし、409競合、422未対応設定、503 Agent unavailable。失敗時は内部コマンドや機密情報を直接返さない。

WSメッセージはschema_version、type（snapshot/metrics/event/heartbeat）、sequence、timestamp、payload。再接続時はsnapshotを取得。購読対象を限定し、遅いクライアントのキューは上限付き、欠落通知を返す。実験保存はWS配信から独立させる。

## 8. 永続化

SQLiteテーブル: schema_migrations、interfaces、profiles、topologies、operations、experiments、metric_samples、events、scenarios、scenario_runs、audit_logs、users/sessions（採用認証方式に応じる）。metricsは対象ID、時刻、実験IDでindex。時刻はUTC epoch ms、elapsed_ns等は整数。設定profileと実験メタデータはJSONでバージョン管理してもよい。Agentは独立した復旧journalを権限分離された永続ディレクトリに保持する。Web DBはAgentの復旧に必須としない。

既定保持期間30日、実験のpinで保持可能、設定可能な容量上限を設ける。ディスク不足時は実験記録の失敗を明示し、監視/制御と分離する。CSVのユーザー入力セルは数式注入対策、時刻と単位を明示。保存・exportはストリーミング/ページングし巨大配列を避ける。

## 9. セキュリティと運用

- Web APIは専用非特権ユーザー、既定127.0.0.1 bind。外部公開時はTLSと認証を必須にする。初期管理者はローカルCLIで作成し、固定パスワードを配布しない。
- 管理者（変更可能）と閲覧者（監視のみ）のRBAC。セッションCookieはHttpOnly/SameSite、HTTPSでSecure、CSRF token、WS Origin検証。
- AgentはUnix socketのアクセス権・peer credentialを検証し、構造化RPCのみ許可。ネットワーク変更にCAP_NET_ADMIN、捕捉に必要な場合のみCAP_NET_RAW。機能毎に権限を最小化しsystemdで制限する。全体をrootで実行しない。
- execが必要なら固定実行ファイル・引数配列・timeout・出力上限を使用。shellを介さない。UIから任意コマンドや任意ファイルパスを受け付けない。
- 管理経路保護、ローカル緊急復旧CLI、dry run、監査ログ、明示的な復旧状態を必須とする。
- 起動時は観測とjournal照合を行い、確定済み設定を勝手に再適用しない。OS再起動後の自動復元は明示opt-inでNIC同一性を再確認する。
- Agent停止やホスト停止時の物理bypassは保証しない。高可用性が必要なら外部ハードウェアを別途検討。

## 10. ディレクトリ構成

```text
netlab/
  AGENTS.md
  README.md
  docs/
    design.md
    openapi.yaml
    operations.md
  cmd/
    netlab-web/main.go
    netlab-agent/main.go
    netlabctl/main.go
  internal/
    domain/
    api/
    auth/
    agent/
    kernel/             # interfaces + linux implementation
    interfaces/
    tc/
    topology/
    transaction/
    metrics/
    flows/
    experiment/
    scenario/
    store/
    audit/
    config/
    webui/              # embed.go + build output dist/
  frontend/
    src/
      app/
      pages/
      features/
      components/
      api/
      hooks/
      i18n/
    package.json
    package-lock.json
  migrations/
  configs/netlab.example.yaml
  deploy/systemd/
  Makefile
  go.mod
  go.sum
```

Goのdomain/service層からHTTP、SQLite、netlinkの実装を分離。kernel操作interfaceを定義する。frontend buildはinternal/webui/distへ出力しgo:embedは同一パッケージ配下を参照する。開発時はVite proxy、本番は同一origin。SPA fallbackはAPIパスを除外する。

## 11. 開発フェーズと完了条件

| Phase | 実装 | 完了条件 |
|---|---|---|
| 0 | scaffold、Mantine、domain、設定 | Go/TS build、lint、UIが起動 |
| 1 | Agent IPC、認証、NIC読み取り、monitor | 実NICの一覧、bps/ppsグラフ、権限分離 |
| 2 | Endpoint egress TC、plan/confirm/rollback | vethでdelay/loss確認、管理NIC拒否、期限切れ復旧 |
| 3 | Endpoint ingress IFB、Inline Bridge | 双方向独立制御、bridge復旧、既存設定保護 |
| 4 | 実験記録・統計・export | 実データ保存、欠測/リセット処理、CSV/JSON |
| 5 | scenario engine、実行UI | 時系列適用、中断・失敗・復旧試験 |
| 6 | フロー監視、TCP観測、負荷評価 | 基本5-tuple集計、取得損失明示、性能レポート |
| 7 | 高度なqdisc/class/filter、Router、eBPF等 | 別仕様を作成してから着手 |

初期正式リリースはPhase 0〜6の基本要件達成後。Phase 7およびInline TCP詳細推定は将来機能。Phase 6のフロー監視はまず軽量な集計とし、無制限PCAP保存は行わない。

## 12. 参照資料

- Mantine Vite guide: https://mantine.dev/guides/vite/
- Mantine Charts: https://mantine.dev/charts/getting-started/
- Go netlink qdisc implementation: https://github.com/vishvananda/netlink/blob/main/qdisc_linux.go
- Linux tc-netem manual: https://www.man7.org/linux/man-pages/man8/tc-netem.8.html
