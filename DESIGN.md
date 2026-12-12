# tct — Linux カーネルなしの Windows 用 Docker 互換ランタイム

## 方針

dockless (macOS / Hypervisor.framework) と同じ方式を Windows on ARM64 で実現する。

- **Windows Hypervisor Platform (WHP, WinHvPlatform.dll)** で 1 コンテナ = 1 パーティション(VM)を作る。
- VM の中に Linux カーネルは置かない。EL1 にはすべてのエントリが `hvc` になっている例外ベクタだけを置き、
  ゲストの Linux バイナリは EL0 でネイティブ実行する。
- `svc #0`(システムコール)、ページフォルト、未定義命令はすべて EL1 ベクタ → `hvc` → VM exit でホストに戻る。
  ホスト側 (tct プロセス) が Linux カーネルとして振る舞い、Win32/NT API で応答する。
- gVisor の Sentry に相当する部分をホストプロセスで持つ。WSL1 (pico process + NT カーネル内 lxcore) と違い、
  カーネルドライバは不要で、すべてユーザーモードで動く。

### WSL1 との比較

| | WSL1 | tct |
|---|---|---|
| syscall の捕捉 | NT カーネル内 pico provider (lxcore.sys) | WHP の VM exit (EL0 svc → EL1 hvc) |
| 実装場所 | カーネルモード | ユーザーモード (Go) |
| メモリ管理 | NT VAD | ゲスト物理メモリ + 自前のステージ1ページテーブル |
| fork | NT で COW を自前実装 | ゲストのページテーブルを COW で複製 |
| ファイルシステム | DrvFs/LxFs (NTFS + EA) | イメージレイヤ索引 + container 用 upper ディレクトリ、メタデータは自前 DB |

## レイヤ構成 (Go)

```
cmd/tct            CLI (tct run / pull / serve …)
internal/whp       WinHvPlatform.dll バインディング (ARM64)
internal/vm        パーティション・vCPU・ゲスト物理メモリ・ステージ1ページテーブル・EL1 ベクタ
internal/loader    ELF ローダ (静的/PIE/動的 ld.so)、auxv、初期スタック
internal/kernel    Linux syscall 実装 (プロセス、スレッド、シグナル、fd テーブル、VFS、mm)
internal/vfs       オーバーレイ (レイヤ + upper)、/proc, /dev, tmpfs
internal/net       ソケット → Winsock 変換、epoll
internal/image     OCI レジストリ pull、レイヤ展開・索引
internal/build     イメージビルド (BuildKit の LLB を tct コンテナで実行)
internal/shim      API サーバのコンテナを 1 つずつ動かす子プロセスと、その通信
internal/api       Docker Engine API (named pipe //./pipe/docker_engine 互換)
```

## マイルストーン

1. **M0**: WHP パーティション作成、EL1 ベクタ + ステージ1 MMU、EL0 で `svc` → ホストに戻る。手書き ELF で `write`/`exit` が動く。
2. **M1**: 静的リンクの Linux/arm64 バイナリ (Go の hello, busybox static) が動く。mmap/brk/clone(スレッド)/futex/シグナル。
3. **M2**: OCI イメージ pull (alpine, debian)、オーバーレイ FS、動的リンク (ld-musl / ld-linux)、fork/execve/wait。`tct run alpine sh`。
4. **M3**: TTY、ネットワーク (socket→Winsock)、epoll、ポート公開。
5. **M4**: Docker Engine API サーバ。docker CLI / compose が使える。
6. **build**: `tct build`、`docker build` (BuildKit / 旧ビルダ)、`docker compose build`。
7. 以降: volume、amd64 イメージ (FEX 等の JIT) 、互換性テスト。

## ビルド

- BuildKit からは Dockerfile フロントエンド、LLB の定義、セッション (ファイル転送・認証・シークレット)、gRPC API だけを使う。buildkitd、runc、マウントは使わず、LLB は `internal/build` が実行する。
- 中間結果はレイヤ (diff ID) の列。COPY/ADD は `internal/vfs` の inode 木の上で行い、差分を tar レイヤとして保存する。
- キャッシュキーは「操作 + 入力のキー」のハッシュ。コピー元のファイルは mtime を除いた内容でハッシュする。記録は `<TCT_HOME>/buildcache`。
- RUN はステップごとに子プロセス (`tct build-step`) で実行する。WHP では 1 プロセスが同時にゲストメモリを割り当てられるパーティションは 1 つだけで、2 つ目の `WHvMapGpaRange` は 0xc0370008 で失敗する (Windows 11 26300 x64 で確認)。子の stdin を閉じると中断になるので、親が落ちても残らない。
- キャッシュマウントはどの sharing 指定でも排他 (`locked` 相当)。ロックはファイルで行い、別プロセスのビルドとも競合しない。

## API サーバのコンテナ

上記の WHP の制約のため、`tct serve` はコンテナごとに子プロセス (`tct shim`、`internal/shim`) を使い、複数のコンテナを同時に動かす。

- **寿命**: 子は最初の start で起動し、コンテナの削除かサーバの終了まで残る。動作中の書き込みレイヤのディレクトリ木は子のメモリにだけあり、stop → start ではそれを使い続ける。停止中は VM を破棄し、メモリを OS に返す (残りはコミット 60 MB 弱)。最初の start が失敗したら子も終わらせる。
- **通信**: 子の stdin / stdout に `message` を流す。1 つのメッセージは JSON の長さ、データの長さ、JSON、データの順で、入出力のデータは符号化せずそのまま送る。要求 (start, exec, top, stats) には同じ ID の応答を返し、signal, kill, resize は通知だけ。start / exec で始めたプロセスは要求の ID で表し、その入出力 (data, eof) と終了コード (exit) を同じ経路で送る。終了コードは必ず出力の後に届く。
- **フロー制御**: 入力・出力ごとに未処理のデータを 1 MB に抑え、受け手が処理した分を ack で返す。読まないクライアントが 1 つあっても、ほかの exec や制御は止まらない。受け手がいなくなると close を送り、ゲストの write は EPIPE になる。stdout と stderr は 1 つのキューを通すので順序が保たれる。
- **サーバの再起動**: コンテナは `--rm` を除いてサーバより長く残る。`containers/<id>` に、サーバが設定と状態を `container.json` に、子がディレクトリ木を `tree` に書く (`vfs.SaveRoot`)。ファイルの内容はイメージのレイヤと `upper` にあるので、木だけで足りる。木は各回の停止後 (応答の後なので stop は待たない) と、サーバがいなくなったときに書く。次のサーバは `container.json` を読み、start で新しい子が木を読む。動いていたコンテナは終了コード 255 の停止状態になる。ユーザー定義ネットワークは `networks.json` に残す。ログは残らない。MemFS のコンテナは設定だけが残る。
  - `serve.lock` を持つサーバだけがこれらを扱う。同じ `TCT_HOME` の 2 つ目のサーバには見えず、そのコンテナはサーバとともに消える。
  - 子は `containers/<id>/lock` を持つ。次のサーバの子は、前のサーバの子が保存を終えるのをこれで待つ。
- **終了**: stdin を閉じると子はプロセスを止め、木を保存して終了する。サーバが落ちても同じことが起きるので、子は残らない。削除のときは先に remove を送り、子は保存せずにファイルを消す。30 秒で終わらなければ、親が生きていれば親が、いなければ子自身が強制終了する。
- **異常終了**: 子が落ちてもそのコンテナだけが終了コード 255 で終わり、stderr の末尾が `State.Error` に入る。次の start は最後に保存した木から始まる (なければイメージの状態から)。その後の作成、削除、属性の変更は失われる。
- **フォーク**: 元の子がチェックポイントを書き、新しい子がそこから続ける (`tct fork`)。全スレッドを止める必要があるので、その間だけ出力のフロー制御を外す。外さないと、遅い受け手を待つスレッドが止まれず失敗する。
- **ポート**: ポートはゲストが listen したときに子が開く。それでは競合を報告できないので、サーバが start のときに予約を調べる。
- ログ、attach、状態、イベントはサーバ側 (`internal/api`) が持つ。
- **ログ**: 出力はコンテナごとに新しいほうから 32 MB を覚え、クライアントはそれぞれの位置から読む (`logBuffer`)。遅いクライアントのために出力を捨てず、コンテナの write を待たせる。
  - attach は Docker と同じく、1 MB 遅れると追いつくまで待つ (端末の一時停止でコンテナも止まる)。
  - `logs -f` は、まだ読まれていない出力を上書きするときだけ待つ。3 秒読み進まないクライアントは待たず、飛ばした旨を stderr に出す。Docker はログをディスクに書くので待たせない点が違う。
  - メインプロセスが終わるか kill すると待つのをやめる。止まったクライアントがいても `docker stop` と終了は妨げられない。

コンテナ同士のネットワークはつながっていない。公開ポートに `host.docker.internal` で接続する。サービス名の名前解決はない。

## 既知の論点

- ARM64 WHP の資料が少ない。定義値は Windows SDK の WinHvPlatformDefs.h と QEMU の WHPX arm64 実装を参照する。
- ファイルの Linux メタデータ (uid/gid/mode/デバイス/シンボリックリンク) は NTFS 上にそのまま表せないので、索引 DB で持つ。
- 大文字小文字の区別: upper ディレクトリはディレクトリ単位の case-sensitive 属性を立てるか、ファイル名をエンコードする。
- 分離: dockless と同様に信頼できないイメージ用ではない (ホスト側プロセスはユーザー権限で動く)。将来 AppContainer で囲う。
