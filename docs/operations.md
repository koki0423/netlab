# 運用手順（試験版）

## トポロジー図

トポロジー画面の構成図は Agent が観測した NIC、IP アドレス、所属先を表示する。Inline Bridge の所有状態は管理者が制御可能な場合に表示する。対向情報は管理者が NIC ごとに名前・任意の IP アドレスまたは CIDR・メモを手動登録し、閲覧者も参照できる。複数登録可能で、外部接続の自動検出やカーネル設定の変更は行わない。情報は実験 DB に保存し、DB が利用できない場合は読み書きできない。NIC の ID が変化した場合は既存の登録を自動で別ポートに紐付けず、「未対応付け」に表示する。実際の接続先を確認して編集から再割り当てする。

## フロー・ホスト観測（Phase 6 開発中）

フロー監視は既定で無効。`flow.enabled: true` を指定し、`control.management_physically_separated: true` と `control.allowed_interfaces` に専用 NIC の名前・MAC を設定する。通信制御自体を有効にする必要はない。Agent のみに `CAP_NET_RAW` と `AF_PACKET` を許可する systemd override は `deploy/systemd/netlab-agent-flow.conf` を参照する。通信制御も使う場合は `control.conf` と併用し、両方の権限とアドレスファミリーが有効であることを確認する。Web に raw socket の権限は与えない。

管理者が Live Monitor で対象 NIC、モード、1～300 秒の取得時間を指定して開始・停止する。Endpoint では送受信を集計し、Inline は各 NIC の入力だけを集計する。Inline で 2 NIC を指定する場合は、同じ bridge に接続済みの許可ポートであることが必要。管理 NIC・既定経路を使う NIC・未許可 NIC は拒否する。フローは最大 10000 件をメモリーに保持し、上位 100 件を表示する。上限到達後の新規フロー、対応外パケット、ヘッダー不足、カーネルの packet socket 取得損失を別々に表示する。パケットヘッダーの先頭部分だけを一時的に読み取り、ペイロードや PCAP を保存しない。カーネルの取得損失が 0 でも NIC、オフロード、capture より前の損失がないことは保証しない。表示バイト数は capture 時の Ethernet フレーム長であり、ハードウェアの実線上の値と一致する保証はない。フロー結果は Agent 再起動で消える。

取得時は `recvmmsg` で最大 64 パケットを一括受信し、システムコールが `ENOSYS` を返す環境では `recvmsg` に切り替える。高負荷時は一括受信でも取得損失が発生し得るため、監視画面の取得損失を確認する。

Inline では各ポートの監視ソケットに `PACKET_IGNORE_OUTGOING` を設定し、転送後の送信フレームをカーネルで除外する。カーネルがこのオプションに未対応の場合は Agent に記録を残し、受信後に送信分を除外する。設定時の権限エラーなどは取得開始エラーとして返す。Endpoint は送受信の両方を取得する。[Linux のソケットオプション実装](https://codebrowser.dev/linux/linux/net/packet/af_packet.c.html#4005)

`ignored_outgoing` は Agent が受信後に除外した送信数で、カーネルで除外した分は含まない。対応環境では実際に中継していても 0 になる。`capture_packets` と `capture_drops` は監視ソケットの統計で、送信分を配送前に除外すると対象が変わる。異なる版の取得精度を比較するときは、同じ送信元・宛先の入力フローを選び、実送信数に対する不足数と Agent の CPU 使用率を比較する。

TCP 接続一覧は Agent ホストの確立済み TCP 接続について inet_diag から得た値であり、Inline 通信の推定値ではない。RTT や再送回数を取得できない場合は欠測とする。CPU・softirq は Web ホストの `/proc/stat` の累積差分、メモリーは `/proc/meminfo` に基づく。CPU は初回取得時とカウンター異常時には欠測となる。

## シナリオ定義（Phase 5 開発中）

実験画面で YAML のアップロード・検証とシナリオ実行ができる。サンプルをダウンロードし、端末モードの `target` に選択する NIC ID を指定する。`direction` は `ingress` または `egress` で、省略時は `egress` とする。中継モードでは `a_to_b`／`b_to_a` を使用し、画面でポート A・B を指定する。実行時間は 24 時間以内、イベントは 10000 件以内だが、Agent の復旧 journal の空き容量などによって実行を拒否する場合がある。各イベントには完全な profile を指定する。シナリオなしでは通信品質設定を変更せず、選択 NIC を計測する。通信自体は別の端末やツールで生成する。

### シナリオと既存の通信設定

| 開始時に確定済みの設定 | シナリオで指定できる対象と方向 | 復元後 |
| --- | --- | --- |
| Endpoint 単独受信 | 同じ利用者が所有する NIC に送信を追加できる。送信のみ、受信先行、送信先行に対応する | 追加した送信を解除し、同じ IFB と所有 ID で元の単独受信 profile に戻る |
| Endpoint 単独送信 | 同じ NIC で受信・送信を指定できる | 元の単独送信 profile に戻る |
| Endpoint 双方向 | 全イベントでその NIC を指定する。既存の双方向設定の復旧記録は 1 NIC の両方向をまとめて扱う | 同じ NIC の両方向が元の profile に戻る |
| Inline Bridge | 作成時と同じ順序で A・B を指定する。この順序が各方向の送信ポートを決める | ブリッジを維持して両方向が元の profile に戻る |

単独受信に送信を追加する場合、`restore_on_finish: true` で正常終了すると開始前の受信 profile に戻る。`false` で正常終了すると最後の送受信設定が残る。手動停止、イベント失敗、完了を確定する前の Agent 再起動では、どちらの指定でも復元する。復旧時には、その実行の更新記録、IFB、NIC のキュー構成を照合する。照合できない場合は復旧待ちとなる。復元後の単独受信は手動で変更・解除できる。profile を再適用した方向ではキューやカウンターの値が変わる。

Agent 全体で同時実行できるシナリオは 1 件で、実行中は手動変更を全体で拒否する。シナリオは実験と連動し、イベントを記録する。実験開始からのイベント時間は壁時計のミリ秒差による近似である。イベント自体のシナリオ開始からの経過時間と遅延は Agent の単調時計による。

`sampling_interval_ms` はシナリオ専用観測の間隔として使用し、結果は実行履歴に保存する。観測開始の遅れや欠落は incomplete とし、取得・保存失敗時は failed を記録して実行の停止と復旧を試みる。観測の実行開始からの経過時間は Agent の開始壁時計と Web の単調時計を組み合わせた近似値である。紐付けた実験のサンプリング間隔は Web の設定に従い、シナリオ専用観測とは別に保存される。実行履歴・観測値の保持期間と容量上限は実験記録と共通である。

Web プロセスが停止・通信不能になった場合は Agent がハートビート期限後に停止・復旧する。再起動後は実行を再開せず状態を照合する。復旧に失敗した場合は対象の使用を制限し、`netlabctl scenario-status` と `netlabctl recover-scenario -operation RUN_ID` で確認・再試行できる。シナリオ実行後は Agent の復旧 journal がバージョン 4 となるため、旧 Agent へ戻す前に互換性を確認すること。

Agent の異常終了後にソケットが残り、Web との通信が戻らない場合は、[Agent ソケットの復旧](#agent-ソケットの復旧)を参照する。

## 実験記録（Phase 4 開発版）

設定例の `experiments.database` に認証 DB と分離した SQLite ファイルを指定する。省略時は `database` に `.experiments` を付けたパスを使用する。保存先は Web プロセスから書き込める必要がある。実験 DB を開けない場合は Web と監視・制御を継続し、実験 API は利用不可となる。

実験画面で名称と対象 NIC を選び、管理者が記録を開始・停止する。シナリオなしの場合、モードの選択自体は構成を変更しない。起動時の制御状態は取得できた範囲を記録する。Web API を通る適用・確定・取消・復旧の結果と、確認待ち操作の Agent 状態変化を記録する。イベントの時刻は Web が応答や状態変化を観測した時刻であり、カーネルの変更時刻と厳密に一致する保証はない。CLI や外部プロセスによる変更の完全な履歴を保証するものではない。

実験画面では端末モードの 1 NIC または中継モードの 2 NIC を同一の実験で記録できる。シナリオは任意で、手動停止の場合はシナリオ終了後も記録を続ける。自動停止はシナリオの終了後、またはシナリオなしの場合に指定時間経過後に行う。手動停止を要求すると実行中のシナリオを停止し、復旧結果を確認してから記録を終了する。復旧失敗時は正常終了とせず、状況を照合する。`restore_on_finish: false` ではシナリオの最後の設定が残る。停止時の挙動と設定内容を開始前に確認する。

画面で期間と統計対象の NIC を指定できる。CSV/JSON は記録停止とシナリオの終了・復旧確認後に出力する。「計測 CSV」は NIC ごとの累積カウンター・速度、「イベント CSV」は設定変更の時刻・方向・profile などを列として出力する。時刻は UTC、速度は bps、欠測は空欄である。従来形式の CSV/JSON も維持し、アップロードした YAML は実験結果から取得できる。以前 Web で保存したシナリオと実行履歴は実験画面から取得・参照できる。bps の重み付き平均には、指定期間内の有効区間だけを使用する。設定の delay は実測 RTT ではない。

### 実験とシナリオの保持期間

`experiments.retention_days`（既定 30 日）は実験とシナリオ実行の終了から数える。Web 起動時と以後 24 時間ごとに、期限を過ぎた実験とシナリオ履歴を整理する。更新後の初回起動では既存の記録にも適用される。開始拒否や中断などで Agent の終了時刻がない場合は、Web が終了状態を最後に記録した時刻を使う。

- 実行中、状態照合中、復旧待ちのシナリオと、その実行が使用中の実験は保持する。
- 実験を長期保存するには、更新・期限切れの前に実験詳細で「pin する」を選ぶ。pin 済み、記録中、または保持期間内の実験が一つでも参照する間は、そのシナリオ履歴も参照できる。
- 削除対象の実行履歴は、イベント・観測値とまとめて削除する。実験にアップロードした YAML の内部コピーも、保持期間を過ぎて実験・実行のどちらからも参照されなくなると削除する。ユーザーがライブラリに保存したシナリオ定義は保持する。

容量の目安は `experiments.max_bytes`（既定 1 GiB）で設定する。容量は SQLite 本体と WAL ファイルのサイズで確認し、容量到達やキュー欠落、DB 書き込みエラーは記録失敗として表示する。容量判定は書き込み前に行うため、上限をわずかに超える場合がある。Web の終了・再起動をまたいで記録は自動再開せず、中断または失敗と表示する。

Linux amd64／arm64 を対象とします。TC 制御の機能は既定で有効ですが、管理経路の分離・対象 NIC・journal・権限が未準備のときは準備待ちとなります。通常の起動で設定は自動投入しません。未確定操作の復旧が必要な場合は別途照合・復旧します。`control.enabled: false` は引き続き明示的な無効化です。IFB による受信制御、送受信の同時設定と Inline Bridge は試験機能です。

## .deb パッケージの運用

初回導入で専用アカウント `netlab-agent`、`netlab-web` と共有グループ `netlab-socket` を作成し、実際の UID・GID を `/etc/netlab/netlab.yaml` に書き込みます。管理 NIC の初期値は IPv4、次に IPv6 の既定経路から選び、どちらも使えなければ `lo` とします。複数の経路がある場合や起動時のネットワーク構成が変わる場合は、通信制御を有効にする前に `management_interface` を確認してください。Web の認証 DB と実験 DB は `/var/lib/netlab/` に保存します。

```sh
systemctl status netlab-agent.service netlab-web.service
sudo journalctl -u netlab-agent -u netlab-web -b
```

パッケージは `/usr/bin/` に3コマンドを配置します。初期設定ではフロー取得は無効で、通信制御は準備待ちです。通信制御・フロー取得を使う場合は、以下の運用手順に従って専用 NIC を指定し、必要な systemd override を `/usr/share/netlab/examples/` から選んで配置します。同じ場所にパッケージの実行ファイルパス用の AppArmor プロファイル例があります。

更新は実験を終了し、通信制御の解除・復旧を確認してから行います。新しい版を `sudo apt install ./netlab_<バージョン>_<アーキテクチャ>.deb` で導入するとサービスが再起動します。既存の設定、管理者、実験 DB を引き継ぎます。手動導入から移行する場合は旧サービスを停止し、`/etc/systemd/system/` にある既存の同名 unit と `/usr/local/bin/` の旧コマンドを確認してください。既存の設定ファイルを利用する場合は、サービスの UID・GID と DB の絶対パスを照合してください。

`sudo apt remove netlab` はサービスとプログラムを取り除きます。`sudo apt purge netlab` は `/etc/netlab/netlab.yaml` も削除します。認証・実験 DB、Agent の復旧 journal、これらを所有するアカウントは保持されます。

### リリースの作成

`v1.2.3` のような `vMAJOR.MINOR.PATCH` 形式の新しいタグを push すると、GitHub Actions がタグのソースから Web UI と Linux 用の3コマンドをビルドします。両アーキテクチャのパッケージが揃うと、そのタグの GitHub Release に添付します。

## 準備

1. リポジトリで `make build` を実行し、`bin/netlab-web`、`bin/netlab-agent`、`bin/netlabctl` を `/usr/local/bin` に配置します。`make build` は先にフロントエンドをビルドして埋め込みます。
2. 非特権の `netlab-agent` と `netlab-web` ユーザー、共有グループ `netlab-socket` を作成し、両ユーザーを同グループに所属させます。UID と GID の割り当てはシステム管理者が管理してください。
3. `configs/netlab.example.yaml` を `/etc/netlab/netlab.yaml` にコピーします。`management_interface`、`agent_uid`、`web_uid`、`socket_gid` は実際の値に変更し、`database` を `/var/lib/netlab/netlab.db` に設定します。例の数値は実際のアカウントを意味しません。設定ファイルは両サービスが読めるようにします。
4. systemd のサービス定義を配置し、`netlab-agent` と `netlab-web` を起動します。Web の StateDirectory が作られた後、`sudo -u netlab-web netlabctl init-admin -config /etc/netlab/netlab.yaml -username ADMIN` を端末から実行し、パスワードを非表示で入力します。ユーザーが既に存在する場合、初期化は拒否されます。閲覧者は同様に `create-viewer` で追加できます。
5. `http://127.0.0.1:8080` を開きます。別ホストから利用する場合は SSH のローカルポート転送を使用します。外部アドレスへの直接待ち受けは現時点では禁止されています。

設定画面では各ユーザーが自分のパスワードを変更できる。変更後はそのユーザーの全セッションが終了する。管理者は設定画面からユーザーの一覧表示と閲覧者の追加ができる。追加とパスワード変更は監査ログに記録する。

管理者パスワードを忘れた場合は、サーバーへの SSH またはコンソールから、認証 DB にアクセスできる権限で次のコマンドを実行する。これは上記の標準配置の例であり、設定ファイル・実行ユーザー・管理者名は環境に合わせて変更する。相対パスの `database` を使う場合は Web と同じ作業ディレクトリで実行する。

```bash
sudo -u netlab-web netlabctl reset-admin-password -config /etc/netlab/netlab.yaml -username ADMIN
```

端末で新しいパスワード（12〜72 バイト）を非表示で２回入力する。管理者以外や存在しないユーザーは対象にできず、パスワードはコマンド引数に指定しない。成功時は当該管理者の全セッションを無効化し、`local-operator` による `admin_password_reset` を監査ログに記録する。個別の OS 操作者は sudo などの OS 側ログを確認する。設定ファイルや認証 DB が違うと正しいアカウントを更新できないため、Web が使用するものを指定する。閲覧者の再設定はこのコマンドの対象外であり、サーバー管理者に相談する。

Web と Agent は設定された UID と実際のプロセス UID を照合します。Agent は Unix ソケット接続元の UID を、Web は接続先 Agent の UID を照合します。共有グループには Web と Agent 以外を追加せず、ソケットの親ディレクトリを書き換えられるユーザーを限定してください。権限は両方の UID 照合とソケット権限が必要です。

## TC 制御の準備

管理 NIC と実験対象 NIC が物理的に分離され、管理接続が対象 NIC を経由しないことを運用者が確認してください。対象 NIC の名前と MAC は固定し、設定例の `control` を次のように編集します。値は実環境に合わせます。

```yaml
control:
  enabled: true
  management_physically_separated: true
  allowed_interfaces:
    - name: "eth1"
      mac: "02:00:00:00:00:01"
  journal_directory: "/var/lib/netlab-agent"
```

`deploy/systemd/netlab-agent-control.conf` を systemd の `netlab-agent.service.d/control.conf` として導入し、systemd を再読み込みして Agent を再起動します。この override は Agent のみに `CAP_NET_ADMIN` と専用の永続ディレクトリを与えます。Web には権限を与えません。権限、journal、名前空間を使った kernel 機能検査のいずれかが利用できなければ、制御を開始または適用しません。

Web の「通信品質制御」で対象を選び、物理 NIC の場合はまず「物理 NIC の事前検証」を実行します。ゼロ設定の netem を一時適用して照合後、自動的に元の状態に復旧します。検証中にもキュー内パケットの破棄など通信への影響が発生し得ます。復旧を確認できなければ制御を停止します。検証結果は起動 ID、NIC の識別情報、元の qdisc に結び付けられ、それらが変化した場合は再検証が必要です。

事前検証後、送信方向・値・差分と警告を確認し、plan を適用します。既定 30 秒以内に確定しなければ Agent が復旧します。設定の無効化も同じ plan／確認の手順です。plan は 30 秒で失効します。管理 NIC、既定経路、未許可の名前・MAC、bridge 所属、無線、XDP、管理外の qdisc などは拒否します。

送信単独では、暗黙の `noqueue`、カーネル既定と一致する暗黙の標準 `fq_codel`、標準3バンドの `pfifo_fast`、全 TX キューが同じ標準 `pfifo_fast` の `mq` を扱います。既存の管理外フィルタ、独自の優先度マップ、不明な属性は拒否します。rate は 8 bit/s 単位、delay／jitter は 1 µs 単位で表現できる値のみ受け付けます。netem の内部識別には Agent が生成した seed を使い、利用者が seed を指定する機能はありません。

## 受信制御（試験機能）

試験専用 NIC または veth を、管理 NIC とは別に許可リストへ登録します。Web の「通信品質制御」にある「受信方向（IFB・試験機能）」で対象を選び、プレビュー・適用後、30 秒以内に確定します。実 NIC の新規設定時には同じ NIC と元の状態に対するゼロ設定の一時適用・復旧を自動的に行い、成功した場合のみ設定を適用します。この確認でも通信に影響する可能性があります。期限切れや未確定状態での Agent 再起動時は復旧を試みます。確定済み設定を解除するときは「受信設定を復旧」で内容を確認して実行します。

異なる NIC の単独送信、受信設定および送受信同時設定は、同時に保持し、それぞれ復旧できます。既存の単独送信設定がある同じ NIC に受信設定を追加し、各方向を変更・解除することもできます。確定済みの受信設定に送信設定を追加した場合は送受信同時設定へ移行します。Inline Bridge との同時利用は拒否します。受信設定の新規対象は上記の対応構成、あるいは所有状態を照合した単独送信 netem が必要で、ingress qdisc／filter は未設定である必要があります。IFB や filter の所有状態を確認できない場合は復旧せず degraded になります。

IFB 作成前と作成後に、他の NIC からの参照も調べます。既に制御中の NIC は保存済みの所有情報と照合します。新規 IFB は隔離した名前空間で作成段階ごとの期待属性を調べ、予定 ifindex、ランダムな名前・MAC・alias、起動識別子と併せて変更前に記録します。結果保存前に停止した場合、同じ OS 起動中に Agent を再起動すると、一致した段階まで巻き戻します。隔離検査には Agent の名前空間作成権限が必要です。

復旧を拒否した場合は Agent ログ、journal、リンク属性とフィルタを保存し、所有を確認できないリンクは残してください。作成処理から始まる IFB の事前試験が step recovery failed で停止した場合、Agent は次回起動時に同じ検査を再試行します。既に除去済みのリンクも再照合します。旧記録に証明がなくリンクが残る場合や、外部変更がある場合は運用者の調査が必要です。journal を消して再開しないでください。

送信側の `mq` 復旧には1〜1024本の同じ TX キューと、既定の `fq_codel` または `pfifo_fast` が必要です。標準ツリーは種類と優先度を復元し、ハンドル・統計・キュー内のパケットは保持しません。更新前に制御を解除し、旧版へ戻す場合も新しい記録を旧版で読み込ませる前に解除・復旧を完了してください。

複数の確定済み設定を持つ場合や確定済み設定を更新した履歴がある場合などは、Agent の journal がバージョン 2 になります。単独送信と IFB 設定の同時所有や共有の履歴がある場合は、バージョン 3 になります。対応しない旧 Agent は該当バージョンの journal を読み込めません。新しい Agent は従来のバージョン 1・2 を引き続き読み込めます。

## 送受信同時設定（試験機能）

Web の「送受信の同時設定」で、許可済み NIC の受信と送信に別々の netem 値を指定できます。送信キュー長 1000、上記の送信単独と同じ対応構成、未設定の ingress qdisc／filter が必要です。`fq_codel` はカーネルの既定 qdisc が同種で、既知の標準値に一致する場合のみ対象です。実 NIC の適用時には両方向の一時適用・復旧を自動確認します。プレビュー・適用後、30 秒以内に確定します。期限切れや未確定状態での Agent 再起動時は、送信側から順に両方向を復旧します。

両方向は一つの操作として所有します。確定後の変更は一度に受信または送信の一方向だけ指定し、プレビュー・適用・確認します。「受信だけ解除」または「送信だけ解除」も同様にプレビュー・適用・確認し、残る方向の値を変更できます。解除済みの方向は元の値で再有効化できます。期限切れや取消時は変更前の状態に戻します。受信解除では受信転送を止めますが、復旧可能性を保つため所有 IFB と ingress qdisc は全体の復旧まで保持します。別 NIC の単独送信・受信設定・送受信同時設定とは併用できます。ブリッジとは同時に使用できません。

100% 損失などで IPv6 近隣探索も遮断されると、送信側で待機していたパケットが設定解除後に届く場合があります。試験時は送信時刻だけでなく対向での到着時刻と近隣状態を記録してください。

## Inline Bridge（試験機能）

管理接続から分離したループのない試験ネットワークを用意し、両ポートの名前と MAC を `control.allowed_interfaces` に登録します。ポートの送信キュー長は事前に 1000 とし、qdisc は次の段落に示す構成が必要です。設定された IP アドレス、通常の経路、master、VLAN、XDP や管理外のマルチキャスト登録などを持つポートは拒否します。カーネルが自動生成した IPv6 マルチキャスト経路は条件を照合して扱います。ポートへの IP や管理外マルチキャストの自動設定を無効化する設定は事前に運用者が行ってください。

Inline Bridge は、暗黙の `noqueue`、標準 `fq_codel`、標準優先度マップの `pfifo_fast`、または全 TX キューの子が標準 `pfifo_fast` の `mq` を扱います。`mq` は既定 qdisc が `fq_codel` または `pfifo_fast` で、キュー数が照合できる場合に限ります。未知の設定・フィルターは拒否します。`mq`／`pfifo_fast` は適用前の同等性を記録し、所有 netem と復旧途中の構成を照合して再作成します。暗黙の構成を含め、復旧後のハンドル、統計、キュー内パケットは元どおりにはなりません。OS 全体の既定 qdisc は変更しません。

未確定操作は再起動時に所有状態を照合して復旧します。新 Agent の正常終了後は確定済み中継を保持し、異常終了後は未確定操作とシナリオの復旧後、確定済み中継も元の qdisc に戻します。復旧が失敗した場合はエラーと journal を残し、新たな変更を開始しません。新規の中継では隔離用 namespace、bridge、dummy が使えることが必要です。作成・接続の結果保存前に停止した場合は、事前保存した識別情報・期待属性と照合します。旧記録、異なるカーネル既定値、速度変更や外部変更などで照合できない場合は journal を保持して停止します。対象 NIC、所属、qdisc、ログを確認し、原因が解消するまで journal を削除しないでください。停止中の Agent の復旧には systemd 等による再起動が必要です。

Ubuntu 等で AppArmor の `kernel.apparmor_restrict_unprivileged_userns=1` が有効な場合、非特権 Agent の隔離 netem 検査が AppArmor に拒否されることがあります。必要な環境向けに [Agent 用プロファイル例](../deploy/apparmor/netlab-agent) を用意しています。この例は Agent を従来どおり unconfined とし、その実行ファイルからの user namespace 作成を許可します。全ホスト共通の sysctl は変更しません。導入先の実行ファイルパスと既存ポリシーを管理者が確認し、必要な場合だけ `apparmor_parser` で読み込んでください。

systemd-networkd で専用ポートを管理する場合の設定例です。名前は実際の試験ポートに置き換え、管理 NIC や既存の業務用 NIC に適用しないでください。既存設定より優先される `.network` ファイルとして配置し、対象ポートだけを再設定します。

```ini
[Match]
Name=ens20 ens21

[Network]
DHCP=no
LinkLocalAddressing=no
IPv6AcceptRA=no
LLDP=no
EmitLLDP=no
MulticastDNS=no
```

実際にブリッジを使用する際は、運用者が専用ポートの準備とループがないことを確認してください。

Web の「Inline Bridge（試験機能）」でポート A・B と各方向の netem を設定します。A→B はポート B の送信、B→A はポート A の送信に適用します。実 NIC を含む場合は、新規設定時に両ポートの一時適用・復旧を自動確認します。プレビューを確認して適用後、30 秒以内に確定します。確定後は A・B を同じ順序で選択し、片方向ずつ値を変更できます。変更を取り消すか確認期限が切れると変更前の値に戻ります。ブリッジは STP 無効で管理 IP を持たず、適用・解除で通信が途切れることがあります。既存の NetLab 送受信設定とは同時に使用できません。

期限内に確定しなかった場合や未確定状態の Agent 再起動時は復旧します。確定後は画面の「ブリッジを復旧」で解除します。外部変更などで所有状態を確認できない場合は、自動上書きせず degraded になります。

## 障害時

- `unsupported qdisc tree` は複数の qdisc が所有 ingress との対応済み構成ではないことを示す。対象の qdisc とフィルターを確認し、復旧可能性が確認できない状態を強制的に変更しない。`owned ingress proof missing` は root と ingress の組合せで所有証明が得られなかったことを示す。
- Agent を停止すると画面は欠測を表示し、復旧後に再同期します。systemd の journal で Agent および Web のエラーを確認します。
- Agent の journal は Web の SQLite と別に保存します。Agent は未確定変更を起動時に照合し、所有状態が確認できる場合に復旧します。外部変更や復旧失敗を検出すると degraded になり、新たな変更を停止します。制御を無効にして再起動しても、未処理 journal がある場合は読み取り専用として黙って起動しません。
- Web が利用できない場合、`sudo -u netlab-web netlabctl status -config /etc/netlab/netlab.yaml` で操作を確認し、`sudo -u netlab-web netlabctl recover -config /etc/netlab/netlab.yaml` で所有状態を再検証した復旧を試せます。検証できない状態を強制上書きしません。
- 確定済みの受信設定を Web が使えない状態で元に戻すには、`status` に表示された操作 ID を確認し、`sudo -u netlab-web netlabctl restore-ingress -config /etc/netlab/netlab.yaml -operation 'OPERATION_ID'` を実行します。操作を照合できない場合は変更を拒否します。
- 確定済みブリッジを Web が使えない状態で元に戻すには、`status` の操作 ID を確認し、`sudo -u netlab-web netlabctl restore-bridge -config /etc/netlab/netlab.yaml -operation 'OPERATION_ID'` を実行します。状態を照合できない場合は変更を拒否します。
- 確定済みの送受信同時設定を Web が使えない状態で元に戻すには、`status` の操作 ID を確認し、`sudo -u netlab-web netlabctl restore-duplex -config /etc/netlab/netlab.yaml -operation 'OPERATION_ID'` を実行します。
- 無効化の処理中に Agent が再起動した場合、既存設定が消えた理由を判別できず degraded になることがあります。また OS 再起動後に確定済み設定を勝手に再適用しません。対象が暗黙の `noqueue` または記録と一致する対応構成に戻っていることを運用者が確認した場合、`sudo -u netlab-web netlabctl forget -config /etc/netlab/netlab.yaml -target 'INTERFACE_ID'` で所有記録だけを整理できます。このコマンドは kernel 設定を変更しません。対象 ID を照合できない、qdisc が不明、または他の対象も不整合の場合は手動調査が必要です。
- データベースやその WAL は `netlab-web` の専用ディレクトリに保管し、バックアップ時は SQLite の整合性を確保してください。セッションは 12 時間で期限切れになります。

### 再起動後の送信設定の復旧

物理 Endpoint の送信設定を確定した後に OS が再起動すると、カーネルの netem が消えて Agent が `degraded` になることがあります。管理者が対象単位で照合する手順です。

1. `netlabctl status` で対象の確定操作と `degraded: true` を確認します。対象の名前、ifindex、MAC、物理パス、管理経路、現在の qdisc を起動前の記録と照合します。journal を保全します。
2. Web 専用アカウントで下記を実行します。新しい所有記録には起動時の boot ID が入っています。旧形式では `-previous-boot-id '旧起動時のUUID'` を追加します。旧起動時に保存した値が必要です。

   ```sh
   sudo -u netlab-web netlabctl forget -after-reboot -config /etc/netlab/netlab.yaml -target 'INTERFACE_ID'
   ```

3. Agent は現在の物理 NIC・恒久 MAC と元の標準キューを検査し、旧 boot ID で元の照合値を再計算します。対象は標準の `pfifo_fast`、標準リーフを持つ `mq`、検証可能な暗黙の `fq_codel` です。未完了操作・シナリオ予約・他のステップ所有・外部フィルタ・構成差異がある場合は解除を拒否します。旧 boot ID の指定だけで照合を通過することはありません。
4. 成功時は対象の所有記録と以前の事前試験結果を解除し、確定操作の `effects` に実行者と UTC の解除日時を記録します。保存は1回の journal 更新で行い、カーネルのキュー構成を維持します。他の送信対象も不整合なら `degraded` は継続します。各対象の結果と `status` を確認し、制御を再開する NIC では事前試験をやり直してください。

新しい Agent が物理送信設定を確定すると、該当の所有記録に `baseline_boot_id` を保存します。このフィールドを認識しない旧 Agent はその journal の読み込みを拒否します。

過去の Inline Bridge シナリオで、終了処理のみが `finalize: recovery required` となり予約がすでに解放済みの場合があります。実行 ID・ユーザー・両ポート・イベント列などが解放記録に一致した履歴は、記録済みの状態を保って開きます。送信設定の解除は過去のシナリオの実行結果を書き換えません。

### Agent ソケットの復旧

**1. 起動ログと設定を確認する。** 標準 unit は `/run/netlab` を systemd の `RuntimeDirectory` として管理し、起動失敗後は自動再試行する。手動で再起動する前に、Agent ホストで現在の状態と最初のエラーを記録する。

```sh
systemctl show netlab-agent.service -p ActiveState -p SubState -p MainPID -p User -p Group -p ExecStart -p RuntimeDirectory -p RuntimeDirectoryMode
systemctl show netlab-web.service -p User -p ExecStart
sudo journalctl -b -u netlab-agent.service --no-pager -n 100
```

`agent crash socket recovery` は、制御用 journal に前回の異常終了が記録され、通信制御の復旧を終えた後、古いソケットの検証または削除で失敗したことを示す。`agent crash recovery:` や `unfinished recovery journal` は通信制御側の復旧が先である。journal を保全し、そのエラーを調べる。`socket path already exists` は待受開始時にパスが存在したという情報だけで、観測専用で起動した場合にも発生する。

**2. パスと待受プロセスを照合する。** 両 unit の `ExecStart` が指定する設定で `agent_socket` が一致することを確認する。以下は標準配置の例。パスとユーザー名は稼働環境の値に合わせる。

```sh
sock=/run/netlab/agent.sock
id netlab-agent
id netlab-web
sudo namei -l -- "$sock"
sudo stat -c '%n type=%F uid=%u gid=%g mode=%a dev=%d inode=%i' -- "$(dirname -- "$sock")" "$sock"
sudo ss -xlpn
```

親ディレクトリは Agent 所有で、グループ・その他の書き込みビットが両方とも無効であることを確認する。標準は `netlab-agent:netlab-socket`、モード `0750`。ソケットは `agent_uid` 所有で、通常の作成時は `socket_gid`、モード `0660` になる。`ss` では対象パスの待受 PID と unit の `MainPID` を照合する。待受行が見えない場合も、それだけで古いソケットとは判定できない。

| 確認結果 | 対応 |
|---|---|
| 対象パスで待受中（`existing agent socket is still listening`） | 正規の Agent なら稼働を継続し、Web の接続先、UID、共有グループ、Web のログを確認する。別のプロセスならその管理者とパスの競合を解消する。 |
| 親の所有者・書き込み権限が想定外、パスが通常ファイル・リンク・別 UID の所有物 | 現物を保全し、unit の override と配備時のパス・所有者を照合する。専用ディレクトリの設定誤りは配備側で修正する。出所不明のファイルに対する削除や所有者変更は行わない。 |
| `verify stale socket`、検証中の inode 変更、権限不足、または名前空間の違いで待受を確認できない | パス、採取時刻、UID、デバイス番号・inode、ログをホスト管理者へ引き継ぐ。Agent と同じ実行環境で所有と利用状況を確認できるまで再起動を保留する。 |
| 正規の旧 Agent は終了済みで、専用ディレクトリとソケットの所有を確認できた | 異常終了からの制御復旧では Agent に処理を任せる。Agent は接続拒否（`ECONNREFUSED`）と、検査前後で同じファイルであることを確認してから削除する。観測専用などで自動処理の対象外なら、他の Agent がいないことを確認し、両サービスの `agent_socket` を確認済みの専用ディレクトリ内の未使用名に揃える方法がある。 |

**3. 原因を解消してから起動と疎通を確認する。** Agent が自動復帰していればそのまま確認に進む。停止中なら `sudo systemctl start netlab-agent.service` で起動する。起動回数制限（`start-limit-hit`）に達している場合のみ、先に `sudo systemctl reset-failed netlab-agent.service` を実行する。`agent_socket` を変更した場合は Web も新しい設定で起動する。

ログイン済みの Web ダッシュボードで Agent が「監視中」になり、「NIC 取得」の時刻が更新されることを確認する。制御有効時は `sudo -u netlab-web netlabctl status -config /etc/netlab/netlab.yaml` で `degraded` の値も確認する。`true` の場合は、ソケットの疎通を確認した後も通信制御側の復旧を続ける。

## 制限

- 取得値はホストの観測値です。インターフェース ID は ifindex・名前・MAC に基づく暫定識別子であり、再生成の全ケースを確実に識別するものではありません。将来の制御時は再照合が必要です。
- 管理 NIC、ループバック、各経路表の既定経路に使う NIC の理由を表示します。設定された管理 NIC が存在しない場合は全 NIC に `management_interface_missing` を表示します。SSH トンネルなどの管理接続が通る物理 NIC は自動判定できません。TC は、運用者が物理分離を明示し、対象の名前・MAC を許可した場合に限ってこの未確認理由を扱います。経路が変わらないことも運用者が確認してください。
- ライブ監視履歴は Web プロセスのメモリ内の最新 300 サンプルで、再起動で消えます。永続的な実験記録は別途開始した場合に保存します。NIC 固有速度など、取得できない値は欠測です。
- 接続済み WebSocket のセッション有効性は配信時と少なくとも 30 秒間隔で再確認します。未接続・欠測・30 秒を超える未更新は画面に警告されます。
- systemd override の単独使用と併用は、導入先の設定で確認してください。
