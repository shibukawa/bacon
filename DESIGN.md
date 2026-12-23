# bacon — Linux カーネルなしの Windows 用 Docker 互換ランタイム

## 方針

dockless (macOS / Hypervisor.framework) と同じ方式を Windows on ARM64 で実現する。

- **Windows Hypervisor Platform (WHP, WinHvPlatform.dll)** で 1 コンテナ = 1 パーティション(VM)を作る。
- VM の中に Linux カーネルは置かない。EL1 にはすべてのエントリが `hvc` になっている例外ベクタだけを置き、
  ゲストの Linux バイナリは EL0 でネイティブ実行する。
- `svc #0`(システムコール)、ページフォルト、未定義命令はすべて EL1 ベクタ → `hvc` → VM exit でホストに戻る。
  ホスト側 (bacon プロセス) が Linux カーネルとして振る舞い、Win32/NT API で応答する。
- gVisor の Sentry に相当する部分をホストプロセスで持つ。WSL1 (pico process + NT カーネル内 lxcore) と違い、
  カーネルドライバは不要で、すべてユーザーモードで動く。

### WSL1 との比較

| | WSL1 | bacon |
|---|---|---|
| syscall の捕捉 | NT カーネル内 pico provider (lxcore.sys) | WHP の VM exit (EL0 svc → EL1 hvc) |
| 実装場所 | カーネルモード | ユーザーモード (Go) |
| メモリ管理 | NT VAD | ゲスト物理メモリ + 自前のステージ1ページテーブル |
| fork | NT で COW を自前実装 | ゲストのページテーブルを COW で複製 |
| ファイルシステム | DrvFs/LxFs (NTFS + EA) | イメージレイヤ索引 + container 用 upper ディレクトリ、メタデータは自前 DB |

## レイヤ構成 (Go)

```
cmd/bacon          CLI (docker のコマンド、serve、ui、install、service …)
cmd/bacon-alias    Windows の docker.exe (bacon install docker)。bacon を docker として起動するだけ
cmd/baconw         Windows で bacon.exe をコンソールの窓なしで起動する (bacon service のログイン時の起動)
gui/               トレイのアプリ bacon-desktop (Wails の別モジュール)
internal/whp       WinHvPlatform.dll バインディング (ARM64 / x64)
internal/hvf       Hypervisor.framework バインディング (macOS)
internal/cfunc     macOS のライブラリの呼び出し (cgo なし、purego)
internal/mach      Mach の呼び出し (cgo なし): スタブのプロセス、メモリ、例外 (macOS)
internal/a64       AArch64 のインタープリター (Hypervisor.framework なしの macOS で、直接動かせないコード)
internal/xlate     低いアドレスに固定したプログラムのコードの翻訳 (同上)
internal/kvm       /dev/kvm バインディング (Linux x86-64 と arm64)
internal/winstub   WHP なしの ARM64 Windows のスタブのプロセス (プレースホルダー、ビュー、デバッグオブジェクト)
internal/whptest   コンテナや VP を動かすテストの共通部分
internal/testbin   テストが動かす Linux のプログラム (bacon-contrib の testbin、Linux での出力つき) を落とす
internal/vm        パーティション・vCPU・ゲスト物理メモリ・EL1 ベクタ、ハイパーバイザーなしのスタブ
internal/arm64     AArch64 のステージ1変換テーブル (4 KB グラニュール)
internal/amd64     x86-64 の 4 段のページテーブル
internal/pt        対象のアーキテクチャのページテーブルを選ぶ
internal/loader    ELF ローダ (静的/PIE/動的 ld.so)、auxv、初期スタック
internal/mm        アドレス空間: VMA、デマンドページング、COW、mmap
internal/kernel    Linux syscall 実装 (プロセス、スレッド、シグナル、fd テーブル、ソケット → ホストのソケット、epoll、procfs)
internal/vfs       オーバーレイ (レイヤ + upper)、/proc, /dev, tmpfs
internal/image     OCI レジストリ pull、レイヤ展開・索引
internal/layerfile レイヤのファイル (ブロックごとに圧縮した tar)
internal/container コンテナの組み立て (ルートファイルシステム、マウント、マシン、カーネル)、fork、閉じ込め
internal/lockdown  コンテナのプロセスの閉じ込め (Landlock + seccomp、Seatbelt、Windows の制限付きトークン)
internal/build     イメージビルド (BuildKit の LLB を bacon コンテナで実行)
internal/shim      API サーバのコンテナを 1 つずつ動かす子プロセスと、その通信
internal/procname  コンテナのプロセスにイメージの名前を付ける (タスクマネージャー、ps)
internal/api       Docker Engine API
internal/apisock   API の待ち受け先 (利用者だけの unix socket / named pipe、tcp)
internal/guestguard コンテナから Docker Engine API を守る (接続元のプロセスを調べる)
internal/hostos    OS ごとの小さな操作 (補助のプロセスの起動、ファイルのロック、本人だけのファイル、URL を開く、CPU 時間)
internal/httptap   コンテナの HTTP の接続の中身を読む (モニター)
internal/otlp      コンテナのプログラムが送るトレース (OTLP) を受ける
internal/monitor   組み込みの Web のモニター (bacon ui)
internal/localnames コンテナの名前 (*.bacon.local の DNS、ルーター、認証局)
internal/winevent  Windows のイベントログ
internal/dockercli bacon が使う docker CLI (bacon-docker) のインストール
internal/scaffold  プロジェクトをコンテナに入れるファイル (bacon init)
internal/alias     bacon に docker という名前を付ける (bacon install docker)
```

## レイヤのファイル

レイヤは展開しない。`layers/sha256_<diff ID>.baconfs` に非圧縮の tar の中身を置き (tar そのものではないので、tar のツールが開かない名前にしてある)、コンテナはそれを順に読んでメモリ上の inode の木を作る (`vfs.ApplyLayer`)。ファイルの内容は「tar の何バイト目から何バイト」(`vfs.BlobData`) で、読むたびにそこから取る。ホストの mmap は使わない (ページフォルトでも共有ページキャッシュのページに読み込む) ので、ファイルは圧縮してある (`internal/layerfile`)。

- **ブロック**: tar を 64 KB ごとに分け、1 つずつ misa77 のレベル 11 (`shibukawa/misa77-go`) で圧縮する。末尾に各ブロックの長さの索引があり、どこでも前を読まずに読める。縮まないブロックはそのまま置く。debian:trixie-slim、python:3-alpine、alpine 2 つのレイヤの合計 172 MB が 55 MB になる。圧縮は遅い (1 コアで 54 MB/s) ので、ブロックをコアの数だけ並べて圧縮する (この 172 MB で 1.6 秒)。
- **位置は tar のもの**: `BlobData`、共有ページキャッシュのキー、保存した木、チェックポイントが持つ位置は、非圧縮の tar での位置のままである。diff ID も tar のダイジェストのままで、push や save はブロックを伸ばして元の tar を出す。
- **方式の選び方**: 待たされるのはページフォルトのときなので、伸長の速さを先に見る。Apple M1 で 64 KB のブロック 1 つを伸ばすのに、S2 (`klauspost/compress/s2`) が 27 µs、zstd の最速が 61 µs、misa77 はエントロピー符号なしのレベル 1〜6 が 6〜8 µs、ありの 11〜13 が 17 µs かかる。大きさは元の 42%、34%、46〜35%、30〜27% である。レベル 11 は S2 より小さく、速い。レベル 3 はさらに速いが、コンテナからは差が見えず (debian の全ファイルを読むのに、tar そのものとレベル 3 が 243 ms、レベル 11 が 260 ms、S2 が 280 ms。Python の import はどれも同じ)、S2 より小さくならない。レベル 6 と 12 以上は圧縮が遅すぎる (1 コアで 4 MB/s と 8 MB/s 以下)。256 KB のブロックならさらに 8% 小さくなるが、フォルト 1 回が 59 µs になる。方式は misa77 だけだが、ファイルのヘッダーに番号があり、ほかの方式を足せる。レベルとブロックの大きさは、どれで書いたファイルも読める。開いたファイルごとに伸ばしたブロックを 4 つ持ち、続きの読み出しで同じブロックを伸ばし直さない。
- **ヘッダーの写し**: tar の一覧は、ファイルごとに 512 バイトのヘッダーを読んで中身を飛ばすので、そのままではコンテナの起動のたびにほぼ全部のブロックを伸ばすことになる (debian で起動が 46 ms から 65 ms)。そこで、ヘッダー (と、`archive/tar` が飛ばすときに読む各ファイルの最後の 1 バイトとパディング) をもう一度まとめて置き、順に読むとき (`Read`) はそこから返す。起動は 43 ms になる。ファイルの内容を読む `ReadAt` は写しを使わない。
- **信じないファイル**: ビルドの段が書いたレイヤ (`AddLayerIn`) は、ブロックから得た tar のダイジェストが diff ID に合い、写しがブロックと同じであること (`layerfile.File.Check`) を確かめてからストアに入れる。索引や長さは、ファイルの実際の長さに合うものしか受け取らない。
- **大きさ**: イメージの大きさ (`docker images`、history) は tar の大きさ、`docker system df` とキャッシュの掃除が数えるのはファイルの大きさである。

## コマンドとサーバー

入口は `bacon` 1 つで、docker のコマンドを受け付ける。コンテナはすべて `bacon serve` の中 (コンテナごとの shim) で動き、ネットワーク、ログ、ヘルスチェック、モニターは常にそこにある。

- **サーバーの自動起動** (`cmd/bacon/engine.go`): コマンドは `<BACON_HOME>/serve.json` (待ち受け先、版、PID) を読み、`/_ping` が通ればそのサーバーを使う。なければ `bacon serve --idle 1m` を端末から切り離して起動し (`hostos.Background`、出力は `serve.log`)、応答するまで待つ。同時に起動されても、待ち受け先を取れなかったほうが終わり、両方とも残ったほうを使う。
- **終了**: 自動起動したサーバーは、動いているコンテナがなく、使用中の接続 (要求の処理中、ストリーム、attach や exec のように乗っ取られた接続、開いているモニターの画面) がない状態が 1 分続くと終わる (`cmd/bacon/idle.go`)。次の要求を待つだけの keep-alive の接続は数えない。手で起動したもの、`bacon service` とトレイのアプリが起動したものは終わらない。停止中のコンテナはディスクにあり、次のサーバーが読む。
- **版の違い**: `serve.json` の版とコミットが自分と違えば、動いているコンテナがないときに限り `POST /bacon/shutdown` で止めて起動し直す。コンテナがあれば警告だけ出して使う。`bacon serve stop` も同じ要求で、コンテナを docker stop と同じように止めてからサーバーを終わらせる。インストーラは更新と削除の前にこれを呼ぶ (動いている `bacon.exe` は置き換えられないため)。
- **ストアの場所** (`internal/home`): ホームにドットのディレクトリを増やさず、OS がプログラムのために用意した場所を使う。データ (ボリューム、コンテナ、設定、イメージの記録、ここで作ったイメージのレイヤー) は macOS が `~/Library/Application Support/bacon`、Linux が `$XDG_DATA_HOME/bacon` (`~/.local/share/bacon`。rootless の Docker や Podman と同じ。`~/.config` は dotfiles として同期されることがあり、GB 単位のデータには向かない)、Windows が `%LOCALAPPDATA%\bacon` (Roaming はサインインのたびにネットワークでコピーされるので使わない)。pull したレイヤーは取り直せるので `os.UserCacheDir()` に置き (`image.Store.Cache`)、バックアップの対象から外れる。Windows ではそれも `%LOCALAPPDATA%` なので分けない。ここで作ったイメージ (出どころ `Source` のないもの) を保存するとき、使うレイヤーをキャッシュからデータ側へ移す (`keepLayers`)。キャッシュが消されても、取り直せないレイヤーは失われない。macOS のソケットは、パスに空白 ("Application Support") があると `DOCKER_HOST` にシェルの引用符が要り、Java の URI (Testcontainers) は受け付けないので、キャッシュ側に置く。`BACON_HOME` を指定したときと、古い版の `~/.bacon` があるときは、すべてを 1 か所に置く。閉じ込めた子プロセス (コンテナ、ビルドの段) は環境から場所を求め直さず、親から `Cache` を受け取る。
- **待ち受け先** (`internal/apisock`): 既定は利用者だけが使える `docker.sock` (0600、上の場所)。Windows は docker CLI が unix socket を扱えないので named pipe `\\.\pipe\bacon-<BACON_HOME のハッシュ>` で、DACL を利用者の SID だけにする。TCP は `-H tcp://…` で明示したときだけ。socket と pipe でも `guestguard` は接続元のプロセスを調べる (macOS は `LOCAL_PEERPID`、Linux は `SO_PEERCRED`、Windows は `GetNamedPipeClientProcessId`)。
- **自前のコマンドと委譲** (`cmd/bacon/cli.go`): run、exec、ps、logs、start、stop、restart、kill、rm、pull、images は bacon が API を呼んで行う。フラグは docker と同じ規則 (`spf13/pflag`、`-dit`、`--name=x`、イメージ名から後ろはコンテナのコマンド) で読み、知らないフラグや他のコマンドは、`DOCKER_HOST` をこのサーバーにして bacon-docker に丸ごと渡す (Unix は exec、Windows は子プロセス)。こうすると互換性は本物の docker CLI と同じになり、自前の範囲は少しずつ広げられる。以前の `-name` 形式のフラグは、先頭のフラグに限って `--name` と読む。
- **build**: `bacon build` は buildx に渡す。ビルドはサーバーの中で動き (RUN はもとから別プロセス)、ストアに書くのはサーバーだけになる。プルーンの排他 (`Engine.active`) はプロセスの中のロックなので、CLI のプロセスで別にビルドすると守られないためでもある。`--strace` と、bacon-docker がないときだけ CLI のプロセスでビルドする。
- **docker という名前** (`internal/alias`): argv[0] が `docker` なら docker のコマンドだけを受け付け、bacon 独自のコマンドは docker CLI に渡す (つまり無い)。Unix は `~/.local/bin/docker` から bacon へのシンボリックリンク。Windows はシンボリックリンクに権限が要り、ハードリンクは Program Files のファイルに張れず更新でも古いままになるので、`%LOCALAPPDATA%\bacon\alias\docker.exe` (`bacon-alias.exe` の写し、約 3 MB) と、bacon の場所を書いた `bacon.target` を置き、そのフォルダーを利用者の `Path` の先頭に足す。`docker.exe` はコマンドラインの最初の語を `docker` にして bacon を起動する。
- **`bacon service`**: ログイン時に `bacon serve` を起動する。macOS は LaunchAgent (`KeepAlive` は失敗したときだけ)、Linux は `systemd --user`、Windows は Run キーから `baconw.exe service start`。`baconw.exe` は GUI サブシステムの小さなプログラムで (pythonw と同じ考え)、横の `bacon.exe` をコンソールなしで起動する。bacon.exe はコンソールのプログラムなので、ログイン時に直接起動すると一瞬コンソール (既定の端末が Windows Terminal ならその窓) が開く。bacon.exe 自体を GUI サブシステムにすると、端末が終わりを待たず出力も出ないので分けている。baconw がなければ (go install など) bacon.exe を直接書く。Windows のサービスは別の利用者・別のセッションで動き、利用者のファイルや `BACON_HOME` と噛み合わないので使わない。
- **トレイのアプリ** (`gui/`): Docker Desktop のように常駐する bacon-desktop。[Wails](https://wails.io) v3 製で、Wails の依存がコマンドに入らないよう別モジュール (`replace` で本体を参照) にしている。中身はほぼなく、`bacon service start` でサーバーを起動し、`/events` のストリームを開いたままにして (アプリがある間は使用中の接続になり、サーバーは終わらない)、`bacon ui --print` の URL をウィンドウで開く。ウィンドウを閉じてもトレイに残り、「Quit bacon」(動いているコンテナがあれば確認する) か OS の終了で `bacon serve stop` を呼び、コンテナごと止める。bacon は同じフォルダー、macOS では `/usr/local/bacon/bin`、`PATH` の順に探す。ログイン時の起動は Wails の Autostart で、Windows の Run キーの名前は `bacon service` の `bacon` と重ならないよう `bacon-desktop` にする。アイコンはベーコン (コンテナ) がたくさん挟まったバーガーを斜め上から見た絵で、`gui/icon` がコードで描き、`gui/mkicon` が `.icns` 用の iconset と `.ico` を書く。macOS は `/Applications/bacon.app` (`LSUIElement` で Dock に出ない)、Windows はスタートメニューの bacon。Linux は別パッケージ `bacon-desktop` (`.deb`、`.rpm`)。GTK 4 と WebKitGTK 6.0 が要るので、サーバーにも入れる `bacon` とは分けた。Wails の `purego` タグで cgo なしに作り、ライブラリーは起動時に読む。

## /proc の値

`ps`、`top`、`free`、`netstat`、`ss`、`vmstat` が読む値は、読まれたときに `internal/kernel` が計算する。開いたままのファイルも先頭から読み直すと新しい値になる (procps の `top` はそうする)。

- **CPU 時間**: スレッドは常に「待ち、VP 待ち、ゲスト内、カーネル内」のどれかで、切り替わるときにそれまでの時間を足す (`cputime.go`)。読むときは進行中の分も足すので、システムコールを呼ばない計算ループも数えられる。実測は経過時間なので、その間にホストが別の仕事に割り当てた時間も含む。終わったスレッドとプロセスの分はプロセスとカーネルが引き継ぐ。`docker stats`、`getrusage`、`times`、CPU 時間の時計も同じ値を使う。CPU 時間のタイマー (`ITIMER_PROF`/`ITIMER_VIRTUAL`、CPU 時計の POSIX タイマー) と CPU 時計での `clock_nanosleep` (`TIMER_ABSTIME` も) は `cputimer.go` の `cpuAlarm` で待つ。Linux と同じく、呼んだスレッド自身のスレッド時計での `clock_nanosleep` は EINVAL。
- **全体の CPU**: ゲストのスレッドがホストのどのプロセッサで動いたかは分からないので、`/proc/stat` の `cpuN` には合計を等分して出す。
- **負荷平均**: 裏で動く処理を作らず、読まれるたびに前回からの CPU 使用量で更新する。長く読まれなかった後の最初の値は、その間の平均になる。
- **メモリ**: RSS はページテーブルにあるページの数。イメージのファイルのページはコンテナ間で共有するが、RSS には Linux と同じく全部を数える。`VmHWM` は最大値を覚えている。
- **時計**: `/proc/uptime`、プロセスの開始時刻、`btime` は CLOCK_MONOTONIC に合わせる。x86-64 では bacon の起動時が 1000 秒なので、`uptime` は 16 分ほど長く見える。
- **時計の細かさ**: Windows の Go の時計は 0.5〜1 ms 刻みなので、ゲストに見せる時刻には `QueryPerformanceCounter` と `GetSystemTimePreciseAsFileTime` (100 ns 刻み) を使う (`clock.go`)。Go のタイマーは粗い時計で動き、最大 1 刻み早く鳴る。ゲストからそれが見えるので、待ちとタイマーは鳴った後に細かい時計で確かめ、早ければ待ち直す。
- **/proc/net**: プロセスが開いているソケットから作る。通信は Windows が行うので、`dev` のパケット数は読み書きの回数で、コンテナ内の通信は数えない。`ss` が先に試す NETLINK_SOCK_DIAG はなく、`/proc/net` に切り替わる。
- **cgroup** (`cgroup.go`、`limits.go`): Docker が cgroup 名前空間を分けたときと同じく、`/proc/self/cgroup` は `0::/` で、`/sys/fs/cgroup` にコンテナの cgroup v2 を見せる (`--privileged` でなければ読み取り専用。`mountinfo` と `/proc/mounts` に cgroup2)。JVM、Go (Go 1.25 からは `cpu.max` で GOMAXPROCS を決める)、Node、.NET はこれで大きさを決める。`memory.max` はコンテナの RAM (`-m`、既定はホストのメモリの半分で最大 8 GiB) で、`-m` がなくてもこれ以上は使えないので `max` ではなくその値を出す。`memory.current` と `memory.peak` はゲスト RAM の使用ページ数、`cpu.stat` は CPU 時間と同じ値。スワップはないので `memory.swap.max` は 0。`pids.max` は `--pids-limit` で、それを超える fork と clone は EAGAIN。
  - **cpu.max**: `--cpus`、`--cpu-quota`/`--cpu-period` (と `--cpuset-cpus` の CPU の数) の分に、CFS の帯域制御と同じく抑える。周期は `--cpu-period` によらず 100 ms (`throttlePeriod`)。コンテナの CPU 時間のアラーム (`cpuAlarm`) が周期の quota を使い切ったことを知らせると、ゲストの中のスレッドを止め、どれも周期の終わりまでゲストの外で待つ。止まっているコンテナには何もかからない。`cpu.stat` の `nr_periods`、`nr_throttled`、`throttled_usec` はこれを数える。待っているスレッドも凍結 (pause、チェックポイント) には先に応じるので、それらは周期の終わりを待たない。
  - **cpuset**: `--cpuset-cpus` は `cpuset.cpus` と `cpuset.cpus.effective`、`/proc/PID/status` の `Cpus_allowed` に出る。`sched_setaffinity` はスレッドごとのマスクを持ち、`sched_getaffinity` (つまり `nproc` と Go) はそれと cpuset の共通部分を返す。cpuset の CPU を含まないマスクは EINVAL で、あとで cpuset が変わって共通部分がなくなったら cpuset 全体を返す。vCPU の数も cpuset の CPU の数までにする。ホストの CPU に縛りはしない。
  - **docker update**: 動いているコンテナには shim のメッセージ (`opLimits`) で新しい値を送り、`Kernel.SetLimits` がすぐ入れ替える。メモリはマシンの RAM なので変わるのは次の起動から。

## ファイルのメタデータ

- コンテナの層のファイルの uid、gid、モード、リンクなどは、`tree` (inode の木) にあり、ホストのファイルには中身だけがある。
- **bind mount とボリューム** (`internal/vfs/hostfs*.go`) では、コンテナが変えた分だけをホストのファイルに付ける。Windows は WSL の DrvFs と同じ拡張属性 (`$LXUID`、`$LXGID`、`$LXMOD`) とリパースポイント (シンボリックリンク、FIFO)、Linux と macOS は Podman と同じ `user.containers.override_stat`。WSL からも同じに見え、ほかのコンテナにはホストの監視を通して伝わる。ソケット、デバイス、拡張属性 (xattr) はメモリにだけある。
- **名前** (Windows): 使えない文字、予約された名前 (`con`)、末尾の点と空白は、WSL と同じく U+F000 からの文字に置き換える。`..\evil` のような名前でマウントの外に出たり、`x:y` で NTFS のストリームを作ったりできないためでもある。Linux と macOS では `os.Root` でマウントの中に閉じ込める。

## 再開できる状態 (チェックポイント)

`bacon fork` が写すのは、メモリ、プロセスとスレッド、fd、端末、パイプ、ソケット (コンテナの中のもの)、ファイルの木のほか、ファイルのロック、seccomp のフィルター、CPU 時間の時計とタイマー、待ちの残り時間、System V と POSIX のメッセージキュー、SEM_UNDO、cgroup の使用量 (`internal/kernel/ckstate.go`)。形を変えたら `ckVersion` を上げる。ptrace で調べられている最中のプロセスがあれば失敗する。

## マイルストーン

1. **M0**: WHP パーティション作成、EL1 ベクタ + ステージ1 MMU、EL0 で `svc` → ホストに戻る。手書き ELF で `write`/`exit` が動く。
2. **M1**: 静的リンクの Linux/arm64 バイナリ (Go の hello, busybox static) が動く。mmap/brk/clone(スレッド)/futex/シグナル。
3. **M2**: OCI イメージ pull (alpine, debian)、オーバーレイ FS、動的リンク (ld-musl / ld-linux)、fork/execve/wait。`bacon run alpine sh`。
4. **M3**: TTY、ネットワーク (socket→Winsock)、epoll、ポート公開。
5. **M4**: Docker Engine API サーバ。docker CLI / compose が使える。
6. **build**: `bacon build`、`docker build` (BuildKit / 旧ビルダ)、`docker compose build`。
7. 以降: volume、互換性テスト。

ホストと違うアーキテクチャのイメージ (arm64 の機械での linux/amd64 など) は扱わない。エミュレーション (FEX などの JIT) は作らず、そうしたイメージはエラーになる。

## ビルド

- BuildKit からは Dockerfile フロントエンド、LLB の定義、セッション (ファイル転送・認証・シークレット)、gRPC API だけを使う。buildkitd、runc、マウントは使わず、LLB は `internal/build` が実行する。
- 中間結果はレイヤ (diff ID) の列。COPY/ADD は `internal/vfs` の inode 木の上で行い、差分を tar レイヤとして保存する。
- キャッシュキーは「操作 + 入力のキー」のハッシュ。コピー元のファイルは mtime を除いた内容でハッシュする。記録は `<BACON_HOME>/buildcache`。
- RUN はステップごとに子プロセス (`bacon build-step`) で実行する。WHP では 1 プロセスが同時にゲストメモリを割り当てられるパーティションは 1 つだけで、2 つ目の `WHvMapGpaRange` は 0xc0370008 で失敗する (Windows 11 26300 x64 で確認)。子の stdin を閉じると中断になるので、親が落ちても残らない。
- キャッシュマウントはどの sharing 指定でも排他 (`locked` 相当)。ロックはファイルで行い、別プロセスのビルドとも競合しない。
- **--cache-from** (`internal/build/cachefrom.go`): キャッシュキーはステップと見える内容だけで決まり、別のマシンでも同じになる。`BUILDKIT_INLINE_CACHE=1` か `--cache-to type=inline` のとき、イメージのレイヤを作ったステップのキーと、その出力が下から何枚目までのレイヤかを設定の `bacon.buildcache.v0` に入れる。BuildKit の inline cache (`moby.buildkit.cache.v0`) とは形式が違うので名前を分けている。`--cache-from` のイメージ (なければプルする) のキーは、記録がないときにだけ使う。使えないもの (キーのないイメージ、プルできないもの、イメージ以外のキャッシュ) はビルドの警告にする。
- **# syntax=**: フロントエンドのイメージは動かせないので、docker/dockerfile (と -upstream) はどの版も組み込みのもので処理する。labs の版には labs の機能がないと警告する。それ以外はエラー。

## API サーバのコンテナ

上記の WHP の制約のため、`bacon serve` はコンテナごとに子プロセス (`bacon shim`、`internal/shim`) を使い、複数のコンテナを同時に動かす。

- **寿命**: 子は最初の start で起動し、コンテナの削除かサーバの終了まで残る。動作中の書き込みレイヤのディレクトリ木は子のメモリにだけあり、stop → start ではそれを使い続ける。停止中は VM を破棄し、メモリを OS に返す (残りはコミット 60 MB 弱)。最初の start が失敗したら子も終わらせる。
- **名前**: 子は `<BACON_HOME>/bin/<ビルドごとのキー>/<イメージ名>@container.exe` という `bacon.exe` へのハードリンクで起動し (`internal/procname`)、タスクマネージャなどでコンテナを見分けられるようにする。`bacon run --in-process` (デバッグ用) も同じ名前で自分を起動し直し、`RUN` は `build@container.exe` になる。リンクを作れなければ `bacon.exe` のまま動かす。`bacon.exe` に FileDescription を付けると、タスクマネージャはファイル名の代わりにそれを表示するので付けない。
- **API の保護**: API には認証がなく、ゲストは `host.docker.internal` でホストの 127.0.0.1 に届く。ゲストのためにホストへ接続するプロセスは先に名前付きイベントで自分に印を付け、API は接続元のプロセスを調べて印があれば切断する (`internal/guestguard`)。同じマシンからの接続で接続元が分からないものも切断する。ブラウザはこの検査を通るので、Web ページからの要求は `Origin`、`Sec-Fetch-Site`、`Host` ヘッダで見分けて 403 にする (`internal/api/browser.go`)。
- **イベントログ**: ゲストの exec、exec したプロセスの終了、API への接続拒否を ETW で出す (`internal/winevent`)。`bacon install events` (管理者) が provider `bacon` を登録すると、イベントログが `bacon/Operational` に記録する。登録がなければ書き込みは何もしない (1 回約 55 ns)。fork だけのプロセスはサブシェルなどで数が多いので出さない。引数はパスワードを含みうるので出さず、ゲストが決める文字列は改行などを置き換えて偽の行を防ぐ。読む側が使う定義 (WEVT_TEMPLATE と MESSAGETABLE) は普通は Windows SDK の mc.exe で作るが、SDK に依存せず中身の分からないバイナリをリポジトリに置かないよう、マニフェストと同じ表から DLL を生成する。テストは Windows の TDH に両方を読ませて確かめる。
- **通信**: 子の stdin / stdout に `message` を流す。1 つのメッセージは JSON の長さ、データの長さ、JSON、データの順で、入出力のデータは符号化せずそのまま送る。要求 (start, exec, top, stats) には同じ ID の応答を返し、signal, kill, resize は通知だけ。start / exec で始めたプロセスは要求の ID で表し、その入出力 (data, eof) と終了コード (exit) を同じ経路で送る。終了コードは必ず出力の後に届く。
- **フロー制御**: 入力・出力ごとに未処理のデータを 1 MB に抑え、受け手が処理した分を ack で返す。読まないクライアントが 1 つあっても、ほかの exec や制御は止まらない。受け手がいなくなると close を送り、ゲストの write は EPIPE になる。stdout と stderr は 1 つのキューを通すので順序が保たれる。
- **サーバの再起動**: コンテナは `--rm` を除いてサーバより長く残る。`containers/<id>` に、サーバが設定と状態を `container.json` に、子がディレクトリ木を `tree` に書く (`vfs.SaveRoot`)。ファイルの内容はイメージのレイヤと `upper` にあるので、木だけで足りる。木は各回の停止後 (応答の後なので stop は待たない) と、サーバがいなくなったときに書く。次のサーバは `container.json` を読み、start で新しい子が木を読む。動いていたコンテナは終了コード 255 の停止状態になる。ユーザー定義ネットワークは `networks.json` に残す。ログは残らない。MemFS のコンテナは設定だけが残る。
  - `serve.lock` を持つサーバだけがこれらを扱う。同じ `BACON_HOME` の 2 つ目のサーバには見えず、そのコンテナはサーバとともに消える。
  - 子は `containers/<id>/lock` を持つ。次のサーバの子は、前のサーバの子が保存を終えるのをこれで待つ。
- **終了**: stdin を閉じると子はプロセスを止め、木を保存して終了する。サーバが落ちても同じことが起きるので、子は残らない。削除のときは先に remove を送り、子は保存せずにファイルを消す。30 秒で終わらなければ、親が生きていれば親が、いなければ子自身が強制終了する。
- **異常終了**: 子が落ちてもそのコンテナだけが終了コード 255 で終わり、stderr の末尾が `State.Error` に入る。次の start は最後に保存した木から始まる (なければイメージの状態から)。その後の作成、削除、属性の変更は失われる。
- **フォーク**: 元の子がチェックポイントを書き、新しい子がそこから続ける (`bacon fork`)。全スレッドを止める必要があるので、その間だけ出力のフロー制御を外す。外さないと、遅い受け手を待つスレッドが止まれず失敗する。
- **ポート**: ポートはゲストが listen したときに子が開く。それでは競合を報告できないので、サーバが start のときに予約を調べる。
- **pause**: フォークと同じ凍結点 (`kernel/freeze.go`) で全スレッドを止め、unpause まで留める。cgroup freezer と同じく、止まっている間のシグナルは保留になり、kill したスレッドも再開してから終わる。Docker と同じく SIGKILL と停止シグナルを送ったときは再開させる。ホストからゲストに通知する処理 (`Kernel.enter`: exec、ファイルの通知) は凍結の終わりを待つので、exec と cp による書き込みは 409 で断り、ヘルスチェックは飛ばす。
- **diff / commit / export**: 書き込みレイヤの木は子にしかないので、子が比べる (`container.FilesChanges`、`FilesDiff`、`FilesExport`)。サーバより長く残ったコンテナには起動時のスナップショットがないので、イメージのレイヤから木を作り直し、パスで比べる (`vfs.Changes`)。内容はレイヤ (`BlobData.Layer`) と位置が同じなら同じとみなす。ディレクトリは時刻だけの変化を数えない。`/etc/hosts` など Docker ではバインドマウントのファイルは含めない。
- **ファイルのロック** (`kernel/flock.go`、`vfs/hostlock*.go`): flock、POSIX のレコードロック、OFD ロックはカーネルの表 (inode ごと) が決め、コンテナの中では Linux と同じに振る舞う。bind mount とボリュームのファイル (private でない `HostData`) は、ほかのコンテナ (別のプロセス) とホストのプログラムも使うので、ホストにも同じロックを掛ける。ホストが持つのはコンテナの全所有者の和 (範囲ごとに最も強いレコードロック、最も強い flock)。ロック専用の記述子 (Windows はハンドル) を開き、ロックが 1 つもなくなったら閉じる。ゲストに与える前にホストで取り (取れなければ `EAGAIN`、待つなら 1 ms から 50 ms 間隔で取り直す。シグナルで `ERESTARTSYS`、中の競合は今までどおりすぐ起こす)、カーネルが外した後で、誰も持たなくなった範囲だけホストで外す。
  - Linux は OFD ロック (`F_OFD_SETLK`、3.15 以降) と flock(2)。OFD ロックは記述子に付くので、`HostData` がデータの記述子を閉じたり開き直したりしても消えない (従来の POSIX ロックは同じファイルのどの close でも消える)。OFD ロックのない古いカーネルではホストに掛けず、コンテナの中だけで効く。
  - macOS にも OFD ロックがある (ヘッダにはないが `F_OFD_SETLK` = 90 が使え、Linux と同じ振る舞いを実験で確かめた)。macOS では flock とレコードロックが同じもの (flock はファイル全体のロック) なので、ゲストの flock は最後のバイト (`math.MaxInt64`) のレコードロックとし、レコードロックはその手前までにする。同じコンテナの flock とレコードロックはぶつからず、ホストのプログラムの flock はどちらともぶつかる (macOS ではいつもそう)。
  - Windows は LockFileEx。ロックは強制で、ほかのハンドル (bacon のデータのハンドルも) の読み書きを止めるので、データのない 2^63 より上に掛ける (レコードロック s..e は 2^63+s..2^63+e、flock は 2^63-1)。コンテナどうしは排他になり、Windows のプログラムとはならない。Windows のロックは分割も併合もしないので、範囲を覚えておいて外して掛け直す (型の変更は不可分でない)。
  - `F_GETLK` はホストの競合も、ロック専用の記述子で調べて返す (自分のコンテナのロックは入らない)。`l_pid` は 0 (別の pid 名前空間のプロセスについて Linux が返す値)。ほかのコンテナは OFD ロックで掛けるので、OFD ロックかどうかは区別しない。プロセス間の `EDEADLK` は見つけない。
  - プロセスが終われば OS がホストのロックを外す。チェックポイントから戻したコピー (`bacon fork`) は、スレッドを動かす前にホストのロックを取り直し、取れないもの (元のコンテナがまだ持つもの) はその inode のレコードロックごと、または flock ごと失う。
  - ハードリンクは名前ごとに inode なので、同じコンテナでも別の名前から掛けたロックはホストでぶつかる。ディレクトリの flock はホストに掛けない。
- **ほかのプロセスが変えた名前**: bind mount の木はホストの監視で後から追うので、ほかのコンテナが作ったファイルや消したファイルがすぐには見えない。`O_CREAT` で作ろうとしてホストに既にあれば、それを木に入れて開き直す。木にあるのにホストで開けない (消された) ファイルは、その名前をすぐホストと比べ (`Inode.Recheck`)、変わっていれば開き直す。SQLite のジャーナルはこれに当たる。
- **レジストリ** (`internal/image/registry.go`、`cmd/bacon/settings.go`): `BACON_HOME` の `settings.json` (`InsecureRegistries`、`RegistryMirrors`) と `certs.d` (`BACON_HOME`、`~/.docker`、Windows 以外は `/etc/docker` の下) を serve の起動時と SIGHUP で読む (`setRegistries`。だめなら前の設定のまま。読めたら `daemon reload` のイベントを出す。Windows は SIGHUP がないので起動時だけ)。insecure なレジストリは証明書を確かめない HTTPS をまず試し、だめなら HTTP にする (結果はホストごとに覚える)。ミラーは Docker Hub のプルにだけ使い、マニフェストが取れたミラーで続ける。
- **/info**: MemTotal はホストの物理メモリ、OperatingSystem はホストの OS とバックエンド (`vm.Selected` で一度だけ小さなマシンを作って調べる)。KernelVersion はコンテナに見える `6.12.0-bacon`。`-m` がないコンテナの VM は 2 GiB。
- ログ、attach、状態、イベントはサーバ側 (`internal/api`) が持つ。
- **ログ**: 出力はコンテナごとに新しいほうから 32 MB を覚え、クライアントはそれぞれの位置から読む (`logBuffer`)。遅いクライアントのために出力を捨てず、コンテナの write を待たせる。
  - attach は Docker と同じく、1 MB 遅れると追いつくまで待つ (端末の一時停止でコンテナも止まる)。
  - `logs -f` は、まだ読まれていない出力を上書きするときだけ待つ。3 秒読み進まないクライアントは待たず、飛ばした旨を stderr に出す。Docker はログをディスクに書くので待たせない点が違う。
  - メインプロセスが終わるか kill すると待つのをやめる。止まったクライアントがいても `docker stop` と終了は妨げられない。
  - モニターのログ表示 (`logBuffer.watch`) はコンテナを決して待たせず、追いつけない分を飛ばす。
- **コンテナの名前** (`internal/localnames`): `bacon serve` が `127.0.0.2:53` で `*.bacon.local` に `127.0.0.2` を答え、`127.0.0.2:80` のルーターが Host ヘッダの名前のコンテナの公開ポートへ渡す。Windows がこの DNS に問い合わせるように、NRPT の規則 `.bacon.local → 127.0.0.2` を登録する。登録と削除だけ管理者権限が要るので、モニターの設定画面が `bacon install|uninstall names` を管理者として起動する (`ShellExecuteEx` の `runas`)。`127.0.0.1` の 53、80 番は他のアプリ (kiri) が使うので避ける。設定画面は規則があるかだけでなく、名前を実際に引いて効いているかを見る。HTTPS (`127.0.0.2:443`) は、bacon が作る認証局 (`<BACON_HOME>/names`、鍵は本人だけが読める) で、TLS の SNI の名前ごとに証明書をその場で出す (`ca.go`)。認証局には名前制約を付け、`bacon.local` の下の名前だけに署名できるようにする (IP アドレスは除外)。Windows では利用者のストア (`CurrentUser\Root`) に入れる。管理者権限は要らないが、Windows が利用者に確認する。無効にすると、ストアから外して認証局を消す。
  - OS ごとに違うのは `nrpt_windows.go`、`resolver_darwin.go`、`resolver_linux.go`、`truststore_*.go`、`portuser_*.go` だけで、`names.go` は共通。macOS は `/etc/resolver/bacon.local` (`127.0.0.1:15353`) に登録し、`osascript` の管理者のダイアログ (パスワードだけ。Touch ID はサードパーティには使えない) で `bacon install|uninstall names` を root で動かす。管理者でないと 1024 番より下は `0.0.0.0` でしか開けないので、ルーターは `*:80` と `*:443` で待ち受け、ループバック以外からの接続を切る。答えは `127.0.0.1`。CA はログインキーチェーンの利用者の信頼設定に入れる (`security add-trusted-cert`、macOS がパスワードか Touch ID を求める)。ポートが使われていれば、使っているプロセスの名前と PID をエラーに出す。Linux は systemd 258 以降の dns-delegate に登録し (`127.0.0.1:15353`)、`pkexec` で管理者になる。それより古い systemd には、ほかの名前の問い合わせまで来ない登録の方法がないので、断る。80 番と 443 番を開けなければ 18080 番と 18443 番で待ち受け、URL にポートを付ける (機械全体の設定や実行ファイルの権限は変えない)。CA はシステムのストアと、`certutil` があれば Chrome と Firefox の NSS データベースに入れる。
- **`.bacon.local` の調査**: OS ごとの登録方法、DNS サーバーの待ち受け、ローカル CA の扱いを調べた記録は [docs/local-dns.md](docs/local-dns.md)。
- **docker CLI** (`internal/dockercli`): bacon が自分で行わないコマンドのために、[bacon-contrib](https://github.com/shibukawa/bacon-contrib) が Docker の CLI、compose、buildx のソースから作る `bacon-docker` を使う。利用者が直接起動するものではなく、`PATH` にも置かない。bacon は自分の隣 (Windows は `docker-cli`、macOS は `../docker-cli`、Linux は `/usr/lib/bacon/docker-cli`)、`<BACON_HOME>/docker-cli`、`PATH` の順に探す。インストーラが入れ、自分でビルドした bacon では `bacon install docker-cli` が、bacon のソースに書いた SHA-256 と一致したものだけを `<BACON_HOME>/docker-cli` に展開する。
  - 上流の版を上げるときは、bacon-contrib でリリースを作り、`dockercli.Release` とハッシュを書き換える。
- **モニター**: `internal/monitor` が画面とデータを別のポートで出す。起動ごとのトークンを `Authorization` ヘッダで求める。見るほかに、コンテナの start / stop / restart / 削除、イメージの pull と削除、ボリュームとネットワークの削除ができる (作成と exec はできない)。設計は [docs/monitor.md](docs/monitor.md)。
- **トレース**: ゲストが自分のループバックの 4317 / 4318 に接続し、待ち受けるプロセスがなければ、カーネルが `Kernel.HostPorts` の返す関数に接続を渡す (`hostsvc.go`)。`internal/otlp` が shim の中で OTLP を受け、上限の中に切り詰めた span だけを `opSpans` で送る。溢れた分は捨て、ゲストは待たせない。ホストのポートは使わず、通信量にも数えない。
- **地図**: `monitor/moves.go` が span の木を「場所から場所への移動」に直し、`map.go` がコンテナの名前、IP、公開ポートから相手を探す。並べ方 (`layout.js`)、時間の引き伸ばし (`warp.js`)、描画 (`scene.js`) は画面の側にある。
- **目撃**: 画面を開いている間、カーネルは外から受けた HTTP の `traceparent` を読み (HTTP/1 は `sight.go` で 1 件約 0.3 µs、gRPC などの HTTP/2 は `sight2.go` で約 0.7 µs)、shim がすぐ `opSeen` で送る。頼む側は毎秒 `opWatch` を送り、途絶えれば 5 秒で止まる。溢れた分は捨てる。
- **ファイル**: 画面で頼まれている間だけ、カーネルは外から受けた HTTP/1 の接続の写しを `Kernel.NewTap` の相手 (`internal/httptap`) に渡す。shim の中でファイルを取り出し、メモリに 30 秒置いてから一時フォルダに書く。超えた分は追うのをやめ、ゲストは待たせない。Office などは `bacon convert` (サーバーが起こす子プロセス) が BDF に変換する。
- **span の CPU とファイル I/O**: 同じ `opWatch` の間、カーネルは 10 ms ごとに累計を残す (`usagelog.go`)。shim は span の開始と終了の差を添える。ホストのファイルを扱う時間は `cpuFile` として分けて測り、`/proc` では従来どおり system time に含める。
- **ファイル I/O の計測**: `ioCount` (`internal/kernel/iocount.go`) が、read / write、ページフォルト、共有マッピングの書き戻しで読み書きしたバイト数をプロセスとコンテナごとに数え、`/proc/<pid>/io`、`docker stats` の BLOCK I/O、モニターに出す。メモリ上のファイルとページキャッシュに当たった分は含まない。共有マッピングの書き戻しはどのプロセスの分か分からないので、コンテナの合計にだけ入る。

- **コンテナ間の通信** (`internal/kernel/peers.go`、`dns.go`、`internal/api/peers.go`): サブネットを指定しないネットワークは 10.89.0.0/16 を共有し、コンテナはその全部で 1 つの固有のアドレスを持つ。サブネットを指定したネットワークでは、そこに別のアドレスを持つ (`internal/api/ipam.go`)。子は 127.0.0.1 の空きポートで他の子からの接続を待ち、宛先ポートと送信元を書いたヘッダの後に TCP 接続 1 本、または 2 つのコンテナ間の UDP データグラムを流す。IPv4 のマルチキャストグループ宛てのデータグラム (TTL 1 以上) は、別の種類の接続でグループのアドレスを付けて、送り手のネットワークの他のコンテナすべてに流す (マルチキャストクエリアのない Docker のブリッジと同じく全部に届く)。受け手はそのグループに入ったソケットがあれば、そのポートのソケット (アドレスなしかグループに bind したもの) に渡す (`IP_MULTICAST_ALL` の既定と同じ)。古い bacon のコンテナはこの種類を断るので、ユニキャストの接続はそのまま。IPv6 のグループはコンテナ間には流さない (コンテナのネットワークは IPv4 だけ)。
  - **到達範囲**: サーバが、同じネットワークにいる動作中のコンテナの一覧 (アドレス、名前、接続先、トークン) を start のときと変化のたびに各子へ送る。一覧にない 10.89.0.0/16 と自分のサブネットの宛先は EHOSTUNREACH になる。自分のアドレス (プレフィックス長とゲートウェイつき) も一覧に入っているので、実行中の connect / disconnect でも変わる。サブネットのゲートウェイはホストを指す。
  - **固定アドレス**: start のときに割り当てる。停止中のコンテナが持っていたら取り上げる (compose は作り直したコンテナに同じアドレスを付ける)。自動の割り当ては、まだ起動していないコンテナが指定したアドレスを避ける。
  - **送信元**: 宛先と同じサブネットの自分のアドレスを使う。ヘッダに宛先アドレスはなく、受け側は送信元と同じサブネットの自分のアドレス宛てとみなす。
  - **トークン**: ゲストはホストの 127.0.0.1 に届くので、ヘッダには起動ごとのトークンも要る。同じネットワークにいないコンテナの子はトークンを知らない。
  - **名前解決**: `127.0.0.11` 宛ての問い合わせにカーネルが答え、知らない名前はホストの DNS に転送する (`--dns` があればそちら)。転送はホストのプロセス (コンテナのプロセス) から出るので、ホストのループバックにある DNS (systemd-resolved の `127.0.0.53`、ローカルのリゾルバー) にも届く。ホストの設定は `internal/hostos/dns*.go` が読む: macOS は configd の `dns_configuration_copy` (`scutil --dns` と同じ。ドメインごとのリゾルバー、ポート、VPN の補助リゾルバー)、Windows はアダプタの DNS サーバー (既定ゲートウェイのあるもの、メトリックの順) と NRPT の規則、Linux は `/etc/resolv.conf`。問い合わせの名前で送り先を選び (いちばん長く一致するドメイン)、TCP は名前がわからないので一般のサーバーに送る。設定は 2 秒ごとに読み直す。ホストに何もなければ 8.8.8.8 と 1.1.1.1。検索ドメインは、`--dns-search` がなければ Docker と同じくホストのもの。コンテナは後から増減するので `/etc/hosts` には書かない。名前だけあって IPv6 アドレスがないときは、エラーではなく空の答えを返す (エラーにすると musl が IPv4 の答えも捨てる)。既定のネットワークで `--dns` があり `--link` がないときは、Docker と同じく `resolv.conf` にその DNS サーバーを直接書く (`Spec.DirectDNS`)。ゲストの UDP/TCP はどのアドレスにも出られるのでそのまま届く。
  - **フォーク**: コピーは新しいアドレスになり、ソケットのアドレスも書き換える。元の別名は引き継がない。引き継ぐと `db` のような名前が元とコピーの両方を指してしまう。

## Linux (KVM)

x86-64 の Linux では KVM で動かす。構成は他と同じで、1 コンテナ = 1 VM、ゲストにカーネルはなく、システムコールと例外はホストの Go が処理する。root もデーモンも要らず、`/dev/kvm` を開ければよい。

- **例外の受け取り**: WHP は例外ごとにホストへ exit させられる (exception exit bitmap) が、KVM にはそれがなく、例外はゲストの IDT に配られる。そこで各アドレス空間の最上位 512 GB (PML4 の 511 番、スーパーバイザ専用) に ring 0 のスタブを置く (`internal/amd64/stub.go`)。IDT、VP ごとの GDT・TSS・ring 0 スタック、コードの 1 ページからなり、各エントリは `out ベクタ番号, al` で exit する。ユーザーの RIP・RSP・RFLAGS は CPU が ring 0 スタックに積んだ iretq フレームにあり、ほかのレジスタは KVM が exit ごとに同期する kvm_run の領域 (KVM_CAP_SYNC_REGS) にあるので、ホストはどちらも ioctl なしで読み書きする。戻るときはスタブが iretq する。
- **システムコール**: `#UD` で受けると、AMD の KVM は `#UD` を常に横取りして命令をエミュレートしてから戻すため、exit が 2 回になる。KVM では EFER.SCE を立て、LSTAR をスタブの入口にして SYSCALL を直接 ring 0 に入れる。入口はすぐに `out` し、ホストが RCX・R11・RSP から iretq フレームを作る。以後は例外と同じ扱いになる。
- **ページテーブル**: スタブの表は 1 組だけ作り、その PML4 エントリを新しいアドレス空間すべてに入れる (`amd64.KernelHalf`)。アドレス空間を消すときはそこを解放しない。CR3 の切り替えと TLB のフラッシュは、スタブの戻り道がスタック上の印を見て `mov cr3` で行う。ただし exec の後は古い表がもう解放されていることがあり、その表の上ではスタブ自体が動けない。そのため、別のアドレス空間に移るときは先に KVM_SET_SREGS で CR3 を替える。
- **止まっている VP の状態**: ふだんはトラップの後でスタブの中 (戻り道の先頭、RSP はフレームのエラーコード) にいる。キャンセルでユーザーモードのまま止まったときだけ全部が kvm_run にあり、CR3 を替える Run の前にスタブの中へ移す (KVM_SET_SREGS)。キャンセルがスタブの途中に当たったときは、例外を報告する途中ならそのまま `out` まで進め、戻る途中なら戻り道の先頭からやり直す (RAX を退避した区間なら戻す)。
- **キャンセル**: kvm_run の immediate_exit を立ててから、VP を持つスレッドに SIGURG を送る (Go のランタイムはいつ受けても困らない)。入る直前でも実行中でも KVM_RUN が EINTR で返る。入る前に返ったときは、KVM は書き換えたレジスタを読み込まずに古い値で上書きするので、`kvm.VCPU.Run` が戻す。
- **メモリ**: ゲスト RAM 全体を 1 つのメモリスロットにする。まだ割り当てていない部分はホストで PROT_NONE だが、ゲストのページテーブルがそこを指すことはない。返したメモリは mmap で PROT_NONE に戻し、KVM は MMU notifier でそれに従う。共有ページキャッシュは読み取り専用のスロット 1 つにする。
- **VM exit を減らす**: ゲストにカーネルがないので、システムコールと、ページフォルトのたびに VM から出る。出入りは高い (VM から出るたびに IBPB が入る CPU では 1 往復 5 µs)。そこで、フォルトの数と、出なくてよいときの出入りを減らす (`internal/mm`)。
  - **周りも埋める**: ゲストのフォルトでは、イメージのファイルの読み取り専用のページなら、揃えた 256 KB の窓のうち同じマッピングのページも写す (共有ページキャッシュのページなので、コンテナのメモリは増えない)。無名メモリに書いたときは、隣のページがもうあるか、マッピングの端なら、その先の 7 ページも割り当てる (ヒープ、.bss、下に伸びるスタック)。bacon 自身の読み書き (`CopyIn` など) は出入りがないので、そのページだけにする。
  - **先に埋める**: ゲストが mmap した 64 KB までの無名メモリと、brk で伸ばした分の最初の 64 KB は、その場で割り当てる (`Prefault`)。musl の malloc は 1 ページずつ mmap してすぐ使う。mmap ですでに出ているので、フォルトの分の出入りがなくなる。
  - **fork の後**: 子が exec か終了でアドレス空間を手放すと、fork で読み取り専用にしたページのうち親だけのものになったページを、親の側で書けるように戻す (`reclaimCOW`)。子が自分の写しを作ったページも含める。シェルがコマンドを fork するたびに、書くページごとにフォルトしていた。
  - **広げるだけならフラッシュしない**: mprotect は、あるページの権利を狭めるときだけ TLB を無効化する。コピーオンライトで自分だけのページになったものを書けるようにするときもしない。x86 では、古い TLB の項目で起きたページフォルトはその項目を消すので、権利のあるページへのフォルトは何もせずに戻る (`pt.StaleFaultFlushes`)。無効化は、同じアドレス空間で動いているほかのスレッドを VM から出して待つ (シュートダウン) ので、スレッドの多いプログラムでは高い。
  - **ゲストの中で答える**: getpid、gettid、getuid などの ID、set_tid_address、arch_prctl(ARCH_SET_FS)、rt_sigprocmask は、スタブが VM から出ずに答える (`internal/vm/fast_linux_amd64.*`)。LSTAR をその入口にし、`swapgs` で VP ごとの領域 (スタブの半分にあり、ゲストからは見えない) に切り替える。ホストは Run の前にスレッドの ID、シグナルマスク、保留中のシグナルをそこに書き、Run の後でマスクと set_tid_address を読み戻す。rt_sigprocmask は、保留中のシグナルを外すときと、引数がおかしいときはホストに回す。ユーザーのメモリは ring 0 で読み書きする (SMAP なし)。番地はユーザーの範囲に収まるかを先に確かめ、ページフォルトは IST1 で受けて、ホストがそのシステムコールをふつうの道でやり直させる (`fastFixup`)。読み書きが済むまで何も変えない。キャンセルが途中に当たったら、ユーザーモードに戻ったところで出る (`request_interrupt_window`)。全スレッドがブロックしているプロセス宛てのシグナルは、ゲストの中でマスクが変わっているかもしれないので、動いているスレッドをすべて出させる。strace の間は使わない。getpid が 6 µs から 55 ns になる。
  - **時計は vDSO で読む** (`internal/vdso/amd64*`、`internal/kernel/clock_amd64.go`): `clock_gettime`、`gettimeofday`、`time`、`getcpu` は、vDSO が TSC と vvar のページから答える。KVM は vCPU ごとに TSC のずれを 0 にし (`KVM_VCPU_TSC_OFFSET`)、KVM なしのスタブではホストの TSC をそのまま読むので、ゲストの RDTSC はホストのものになる。カーネルの CLOCK_MONOTONIC も同じ TSC から同じ式で出すので、システムコールと vDSO は食い違わない。TSC の速さは正確には分からないので、ホストの CLOCK_MONOTONIC と比べて 200 ms で見積もり、それまでは vDSO もシステムコールにする。その後は毎秒、10 秒でホストに戻るように速さだけを直す (±100 ppm まで)。新しい速さは古い速さでの今の値から始まるので、時計は飛ばない。TSC が invariant でないか、ホストの Linux が TSC で時計を持っていなければ (`vm.TSCStable`)、Go の時計とシステムコールのままにする。vDSO のコードは Go のアセンブリで書き、印を頼りに写す (systrap のスタブと同じ)。vvar のページはスタックとシグナルの踏み台の間の空きに置く (踏み台の上はスタブのもの)。`time.Now` が 15 µs から 40 ns になる。Windows の x64 では、ハイパーバイザーがゲストの TSC にずれを付け、その値を教えない。そこで、ホストの TSC を 2 回読む間にゲストの TSC を読み、ずれのある範囲を絞る (`guesttsc_windows_amd64.go`)。範囲が 4000 刻み (1 µs ほど) 以下になったら使い、そのあとも CPU ごとに毎秒確かめる。合わない値が 1 つでもあれば、ずっとシステムコールに戻す。
  - **ARM64 の WHP と Hypervisor.framework でも同じ** (`internal/arm64/fast_arm64.*`、`internal/vm/fast_arm64.go`): vCPU ごとのベクタのページの、下位 EL の同期例外の入口に置く。答えはスクラッチのページ (TPIDR_EL1) にあり、getpid から gettid までは番号で引く表である。rt_sigprocmask はユーザーのメモリを LDTR / STTR (EL0 の権限) で読み書きするので番地を調べなくてよく、フォルトは EL1 の例外として受けて、保存しておいた ELR、SPSR、ESR を戻し、ホストへの道に回す。x86 と違い、キャンセルが途中に当たったときはホストがその場で始末する (`arm64.FastStop`): 効果が出る前 (印の命令で分かる) ならレジスタを戻して `svc` の前に、後なら次の命令に置く。ユーザーモードへ戻ったところで出る仕組みが要らない。getpid が 7.2 µs から 20 ns になる。macOS (Hypervisor.framework) と arm64 の Linux の KVM でも同じものを使い (`hasFastCalls`)、`hv_vcpus_exit` で止めた vCPU が速い道の途中にいれば、`leaveFast` が `FastStop` で EL0 に戻してから扱う。M1 では getpid が 1.8 µs ほどから 60 ns になる。スタブとインタープリターの版にはない。
  - **パイプの読み出しをまとめる**: 1 行ずつ書くプログラム (busybox の awk) の出力を読むと、読み手は 1 回に 1〜2 行しか取れず、そのたびに出入りする。書き手が流し続けているとき (同じスレッドが 20 µs 以内の間隔で 3 回以上、ブロックせずに書いた) だけ、手元より多くを求める読み手は、求めた量がたまるまで待つ (`pipe.coalesce`)。書き手が書く以外のことをすると、待ちはその場で終わる: ほかのシステムコール (書いたことへの答えを読むなど)、ブロック、別のパイプへの書き込み、終了 (`Thread.stopStream`)。書いて答えを待つ使い方は遅れない。システムコールなしに計算を続ける書き手のときだけ、最長 1 ms 待つ (Go のタイマーはこの機械で 1 ms ほどの細かさしかないので、それより短くは区切らない)。待つ読み手は待ち行列から外れ、書き手は量がたまったときだけ起こす。`awk | cat` で 20 万行が 3.0 秒から 2.45 秒、1 バイトの往復は変わらない (どちらも 80 µs ほど)。
  - **すぐ起こされる待ちは回って待つ**: ブロックしたスレッドは Go のチャネルで眠り、別のコアから起こされると動き出すまでに十数 µs かかる。パイプでの 1 バイトの往復は、出入り 4 回のほかにこれが 2 回あり、80 µs かかっていた。前の `Block` が 50 µs 以内に終わったスレッドは、眠る前に 50 µs までチャネルを見て回る (`spinBlock`)。長く待ったスレッドは、次に短く待つまで回らない。VP が足りないときと、待ち時間 0 のときも回らない。往復は 25〜45 µs になった。
  - **VP を手放す**: 動けるスレッドが VP より多いとき、スレッドは VP を 5 ms 持ってから手放す (`VCPU.ShouldYield`)。以前はシステムコールのたびに手放し、そのたびに待っている全スレッドの後ろに並んでいた。
  - 同じ機械 (Ryzen AI 9 365) で、gcc でソースを 30 回コンパイルするのが 2.0 秒から 1.1 秒、`/bin/true` を 200 回が 0.40 秒から 0.27 秒、100 個のスレッドを回す `testdata/x64/threads.c` (musl) が 10 秒から 0.3 秒になった。パイプで行ごとに書くような、システムコールの数で決まる負荷は変わらない。
- **閉じ込め** (`internal/lockdown`、`container.Confine`): コンテナのプロセス (shim の子) とビルドの段のプロセス (`build-step`) は、最初のゲストのコードが動く前に自分を閉じ込める。bacon の不具合を突いてプロセスを乗っ取ったゲストが、ユーザーの権限でホストのものに触れないためである。
  - **Landlock**: 読めるのはイメージ (`layers`、`images`、`blobs`)、`/etc` とそのリンク先 (`/run/systemd/resolve`、`/usr/share/zoneinfo`、`/usr/share/ca-certificates`)、`/proc`、`/sys`。書けるのは自分のディレクトリ (`containers/<id>` と `/dev/shm/bacon-UID/<id>`、`container.OwnDirs`) と bind mount (`:ro` は読むだけ)。デバイスは `/dev/kvm` と `/dev/null` などだけ。プログラムは実行できない (KVM なしのスタブは memfd から始まり、Landlock の外)。ほかのプロセスへのシグナルと抽象 Unix ソケットも閉じる。ネットワークはコンテナの通信がどこへでも出るので閉じない。全スレッドに `LANDLOCK_RESTRICT_SELF_TSYNC` (ABI 8) で掛ける。ないカーネルではスレッドごとに掛ける。`syscall.AllThreadsSyscall` は cgo のあるプログラムでは使えず、purego (動画のコーデックに使う) がリンクされていても同じなので、自分でシグナルを送ってハンドラの中で掛ける (`threads_linux.go`、libcap の psx と同じ考え)。掛けたスレッドには子のスレッドが受け継ぐ印 (timer slack を 1 ns 変える) を付け、印のないスレッドが見つからなくなるまで繰り返す。スレッドごとに掛けるとドメインもスレッドごとに分かれ、あるスレッドが起動したスタブに別のスレッドからシグナルを送れないので、KVM なしのときはシグナルの制限を外す。動画のデバイス (`--device /dev/video10`) があるときは、GPU のドライバー (`/usr/lib` など) と `/dev/dri`、`/dev/nvidia*` も開ける。
  - **seccomp**: 名前空間 (unshare、setns、名前空間を作る clone)、mount の類、ほかのプロセスへの ptrace と process_vm_*、pidfd_getfd、bpf、perf_event_open、userfaultfd、keyctl、モジュール、kexec、io_uring などを EPERM にする。KVM のときは execve と ptrace も。clone3 は ENOSYS (引数がメモリにあって調べられない。Go は clone に戻る)。32 ビットと x32 のシステムコールも ENOSYS (番号が違い、表では捕まえられない)。systrap のスタブは自分のフィルターでゲストのシステムコールを捕まえるので、こちらは殺さずにエラーにする。arm64 のスタブは `SECCOMP_RET_TRACE` で捕まえるが、エラーのほうがそれに勝つ。そこで arm64 では `SECCOMP_RET_TRAP` にする (TRACE に勝つ)。スタブでは bacon が `SIGSYS` をゲストのシステムコールとして扱い、bacon 自身のプロセスでは信号ハンドラが EPERM を返す (`seccomp_linux_arm64.go`)。clone3 だけはどちらでも ENOSYS にする。glibc がすべての信号を塞いで呼ぶので、`SIGSYS` ではプロセスが死ぬ。
  - **前もって開くもの**: 閉じ込めた後では届かないもの。共有ページキャッシュはほかのプロセスが持つ memfd を `/proc/<pid>/fd` から開くが、Landlock はドメインの外のプロセスへの ptrace の類を拒むので、先に開く (`pcache.Default`)。ゲストの接続を通す印のファイル (`guestguard.MarkProcess`)、`/dev/kvm` も先。
  - **fork**: コピーの書き込み可能な層とチェックポイントは、元のコンテナのディレクトリの中 (`forks/<newID>`) に書き、閉じ込められていないサーバーが本来の場所へ移す (`container.TakeFork`)。チェックポイントには移した後のパスを記録する (`vfs.Saver.As`)。コンテナのディレクトリ自体は、プロセスには消せないので、サーバーが消す (`container.RemoveDirs`)。
  - 閉じ込められなければ (Landlock のないカーネル) 警告して動かす。`BACON_LOCKDOWN=require` なら起動に失敗し、`=off` なら閉じ込めない。再起動で bind mount が増えると、増えた分には届かない。
  - **Windows** (`lockdown/sandbox_windows.go`、`container/confine_windows.go`): 動き出したプロセスが届くファイルは絞れないので、サーバーが制限付きトークンで起動する。制限 SID は Everyone、Users、RESTRICTED と、bacon が決めた SID (`S-1-9-…`)。Windows は利用者と制限 SID の両方に許されたものだけを開かせるので、利用者のファイル (利用者、SYSTEM、Administrators だけに許すもの) は開けない。
    - **ストア**: `BACON_HOME` の `layers`、`images`、`blobs`、`tmp` の ACL に、読むための SID を足す。コンテナやビルドの段が書くディレクトリには、ディレクトリごとの SID を足し、その SID を持つプロセスだけが書ける。
    - **bind mount** (`vfs/hostbroker_windows.go`、`shim/hostfiles_windows.go`): どこにあるか分からない利用者のファイルの ACL は変えない。サーバーがマウントの根から相対に開いて (`NtCreateFile`、リパースポイントはたどらない)、ハンドルを子へ複製する。読み書きは子がそのハンドルで直接行うので速さは変わらず、開く、一覧する、消すなどは 1 回ごとにパイプを往復する (Snapdragon X2 で、1000 個のファイルの作成が 0.34 秒から 0.71 秒、読み込みが 0.14 秒から 0.18 秒。コンテナの起動は約 20 ms 増える)。
    - **WHP**: デバイスは Authenticated Users にしか開けない。それを制限 SID に足すと `C:\` などにも書けてしまうので、VM を作る間だけ使う偽装トークンをサーバーが渡し、子はゲストのコードが動く前に捨てる。そのため、残るコンテナの再起動は新しいプロセスで行う。残らないコンテナ (`--rm`) はプロセスを使い続け、再起動のときにトークンをもう一度受け取る (ゲストのコードが動いたあとのプロセスが、短い間それを持つ)。
    - **名前付きオブジェクト**: 子は作れない。共有ページキャッシュはサーバーが作ったものを NT の名前で開き、`guestguard` の印はサーバーが付ける。
    - **そのほか** (`lockdown_windows.go`): 管理者のトークンにある特権 (SeDebug、SeBackup、SeRestore など)、子プロセスの起動 (WHP のとき。スタブは子プロセスなので残す)、注入される DLL とネットワークや低い整合性の DLL を捨てる。
    - **残るもの**: その PC の全利用者が読めるファイル (Windows、Program Files、`C:\` の直下に作ったフォルダーなど) は読める。共有ページキャッシュは、どのコンテナのプロセスも書ける。ネットワークは閉じない。
    - AppContainer は使わない。ループバックへの接続とサーバーソケットに、管理者の設定が要る。
  - **ビルドの段**: 書けるのは自分のディレクトリ、使うキャッシュマウント (`buildcache/mounts/<hash>`) と、作ったレイヤーの置き場 (`containers/<id>-layers`) だけ。レイヤーはそこに書き (`image.AddLayerIn`)、閉じ込められていないビルドのエンジンが中身のダイジェストを確かめてからストアに移す (`Store.TakeLayer`)。段の答えは信じない: 出力のレイヤーは、入力にあったものか、そうして受け取ったものでなければならない。段が手元のほかのイメージのレイヤーを混ぜ込めないためである。
- **共有ページキャッシュ** (`internal/pcache`): memfd に置き、プロセスが使っている間だけ残る (Windows のセクションと同じ)。名前がないので、使っているプロセスの一覧 (pid、開始時刻、fd) を一時ディレクトリに書き、他のプロセスは `/proc/PID/fd/FD` から同じメモリを開く。 メモリを 16 KB のブロックで写すバックエンド (Windows と macOS のスタブ) は、ページが 16 KB の別のキャッシュを使う (`vm.CacheUnit`、`pcache.OpenUnit`)。macOS のスタブは、キャッシュのデータの範囲から作った読むだけの memory entry (`mach.MemoryEntryOf`) から写す。最大の保護も読むだけなので、スタブの中のゲストのコードが `vm_protect` を呼んでも書けるようにはならない。実行するコードは、もともと書き換えた写しなので、読むだけで足りる。
- **その他の OS 依存部分**: bind mount の監視は inotify (ディレクトリごとに watch)、API への接続元は `/proc/net/tcp{,6}` のソケットの inode を `/proc/*/fd` から探して調べる。プロセスの開始時刻は `/proc/PID/stat`。
- **KVM なし**: `/dev/kvm` を開けなければ、ゲストのコードをスタブプロセスの中で動かす (`internal/vm/systrap_linux*`、`sysemu_linux*.go`)。既定は systrap: スタブの seccomp のフィルターがゲストのシステムコールを `SIGSYS` にし、スタブの中の信号ハンドラが共有メモリで bacon に渡して待つ (gVisor と同じ)。ptrace は使わない。スタブはアドレス空間ごとにあり、マッピングを消す変更は、その場ですべてのスタブから消す (`mm.AddressSpace.Watch`)。スタブの言うことはゲストが偽れるからである。seccomp が使えなければ、ゲストのスレッドごとのスタブを `PTRACE_SYSEMU` で動かす。ゲスト RAM は memfd に置き、スタブにはページテーブルのとおりにフォルトのたびに写す (TLB の代わり)。`BACON_BACKEND=systrap|ptrace|kvm` で選べる。詳しくは [docs/linux-without-kvm.md](docs/linux-without-kvm.md)。
- **arm64**: `/dev/kvm` が開ければ KVM で動かす (`internal/vm/hv_linux_arm64.go`)。EL1 のスタブは Hypervisor.framework や WHP と同じものだが、ゲストの hvc は KVM が PSCI / SMCCC の呼び出しとして答え、ホストに来ない。Linux 6.4 の SMCCC フィルタは X0 の関数番号で選ぶので、アーキテクチャの範囲の番号は回せず、結局 X0 を空けることになる。そこでスタブは、メモリのないゲスト物理アドレス (RAM の直前) に写したページへの書き込みで出る (`KVM_EXIT_MMIO`、`arm64.MMIOVectors`)。ページの中の位置がベクタを表す。書き込みには番地のレジスタが要るので X1 を使い、ユーザーの X1 はスクラッチのページに置く。スタブは X0〜X8 と ESR などもそこに書くので、システムコールの出入りにレジスタの読み書き (KVM_GET_ONE_REG、1 個ずつ) は要らない。KVM は書き込みを次の KVM_RUN で済ませて命令の後へ進めるので、ホストは出たところで immediate_exit を付けてすぐ一度走らせ、止まった vCPU がいつも決まった状態 (スタブの戻り道の頭) にあるようにする。キャンセルは x86 と同じ (immediate_exit と SIGURG)。戻り道の途中で止まった vCPU は、残りをホストがやってユーザーモードに置く (`leavePost`)。vCPU はマシンを作るときに全部作る: KVM は vCPU を作るたびに VM のカウンタのずれを設定し直すので、後から作るとゲストの時計が戻る。QEMU (TCG、EL2 をエミュレート) の中の入れ子の KVM でしか試していない。KVM がなければスタブプロセスで動かす (`internal/vm/stub_linux_arm64.go`)。macOS と Windows のスタブと同じ形で、システムコールは seccomp の `SECCOMP_RET_TRACE` で受ける。`BACON_BACKEND=kvm|ptrace|interp` で選べる。
- **未対応**: 音声出力 (捨てる)、GPU とビデオコーデック、イベントログ。

## macOS の閉じ込め

- **Seatbelt** (`internal/lockdown/lockdown_darwin.go`、`container/confine_darwin.go`): Linux と同じく、コンテナのプロセスとビルドの段のプロセスは、最初のゲストのコードが動く前に `sandbox_init` (cgo なし、`internal/cfunc`) で自分を閉じ込める。プロファイルは `(allow default)` から、Landlock が閉じるものを閉じる。
  - **ファイル**: 読めるのはイメージ (`layers`、`images`、`blobs`)、自分の実行ファイル (`bin/<hash>`)、システムのもの (`/System`、`/usr/lib`、`/usr/share`、`/private/etc`、`/private/var/db/timezone`、`/private/var/run/resolv.conf`、Core Audio がプロセスに読み込む `/Library/Audio/Plug-Ins` など) とルートディレクトリ (dyld が共有キャッシュを探すのに読む)。書けるのは自分のディレクトリ、bind mount (`:ro` は読むだけ)、スタブの翻訳のキャッシュ (`cache/xlate`、共有ページキャッシュと同じくコンテナの間で共有)。`stat` はどこでもできる (Landlock と同じ)。Seatbelt はリンクをたどった後のパスで調べるので、パスは先にたどる (`/tmp` → `/private/tmp`)。
  - **プログラム**: 起動できるのは `bacon-stub` と virglrenderer の `virgl_render_server` だけ。Unix ソケットは mDNSResponder と syslog と `Policy.Sockets` だけ。シグナルは同じ sandbox の中だけ。
  - **閉じないもの**: Mach のサービス、IOKit、ネットワーク。Hypervisor.framework、Core Audio、Metal、スタブの task port が使い、ネットワークはコンテナのものだからである。
  - **スタブ**: sandbox の中で sandbox は作れない (`sandbox_init` は `EPERM`)。閉じ込めたプロセスのスタブは、すでに sandbox の中にいれば (`sandbox_check`) 自分の `(deny default)` を省く。その代わり、コンテナのプロファイルがスタブのパス (`process-path`) にほぼ何も許さない: dyld が起動に読むもの (`/System`、`/usr/lib`、自分の実行ファイル) と `sysctl` の読み取りだけ。`(deny default)` は操作ごとの規則より弱いので、上で許したファイル、プログラム、ネットワーク、シグナルの操作は、スタブには名前を挙げて閉じる。
  - **GPU**: virglrenderer の置き場 (bacon の `lib/` と `libexec/`、または Homebrew のプレフィックス) を読め、Metal のシェーダーのキャッシュ (`$DARWIN_USER_CACHE_DIR/com.apple.metal`) に書ける。キャッシュがないと、レンダーサーバーが起動するたびにシェーダーをコンパイルし直す (0.5 秒)。
  - **fork**: Linux と同じく、コピーは元のコンテナのディレクトリの中 (`forks/<newID>`) に書き、サーバーが移す (`container/fork_unix.go`)。
  - 拒否は統合ログに出る (`log show --predicate 'eventMessage CONTAINS "Sandbox:"'`)。`BACON_LOCKDOWN=require`、`=off` は Linux と同じ。

## macOS (Hypervisor.framework なし)

- Hypervisor.framework が VM を作れない Mac (仮想マシン: GitHub のランナー) では、ゲストのコードを `bacon-stub` (bacon-contrib の `macos/bacon-stub.c`) のプロセスの中で直接動かす (`internal/vm/stub_darwin_arm64.go`)。Linux の KVM なしの版と同じ考えで、スタブのメモリ、スレッド、例外は Mach の task port で扱う (`internal/mach`)。`BACON_BACKEND=stub|interp` で選べる。
- Mac のページは 16 KB なので、`mm` はゲストの 4 KB のページを 16 KB のブロックにまとめて置く (`vm.PhysMem.NewBlockSpace`)。システムコールは、`svc` を共有メモリで受け渡す踏み台への分岐に書き換える。448 GB より下は使えないので、そこに固定したプログラム (静的なもの、動的リンクで PIE でないもの) はコードを翻訳し (`internal/xlate`)、翻訳できないものはインタープリター (`internal/a64`) で動かす。
- 詳しくは [docs/macos-without-hvf.md](docs/macos-without-hvf.md)。イメージを作る人向けには [docs/image-authors.md](docs/image-authors.md)。

## ARM64 の Windows (WHP なし)

- WHP が使えない ARM64 の Windows (GitHub のランナー) では、ゲストのコードを bacon の実行ファイル自身を起動したスタブのプロセスの中で直接動かす (`internal/vm/stub_windows_arm64.go`)。スタブはローダーのブレークポイントで止めて、最初のスレッドをゲストのスレッドにする。メモリはセクションのビューをプレースホルダーに写し、例外とレジスタはスタブごとのデバッグオブジェクトで扱う (`internal/winstub`)。`BACON_BACKEND=stub|interp` で選べる。
- macOS の版とは、ページテーブルをたどって写すこと、フォルトとトラップの扱い、システムコールのスロットを共有している (`internal/vm/stub_arm64.go`、`stub_fast_arm64.go`)。システムコールの共通コードは、NT のイベントで bacon に知らせて待つ。
- 詳しくは [docs/windows-without-whp.md](docs/windows-without-whp.md)。

## 既知の論点

- ARM64 WHP の資料が少ない。定義値は Windows SDK の WinHvPlatformDefs.h と QEMU の WHPX arm64 実装を参照する。
- 大文字小文字の区別: upper ディレクトリはディレクトリ単位の case-sensitive 属性を立てるか、ファイル名をエンコードする。
- 分離: dockless と同様に信頼できないイメージ用ではない (ホスト側プロセスはユーザー権限で動く)。コンテナのプロセスを閉じ込めて、乗っ取られても届く範囲を狭める (Landlock と seccomp、Seatbelt、Windows の制限付きトークン)。`BACON_LOCKDOWN=require` は、閉じ込められない OS ではコンテナの起動を失敗させる。
