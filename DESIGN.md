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

## 既知の論点

- `tct serve` はコンテナをサーバのプロセス内で動かすため、上記の WHP の制約で同時に動かせるコンテナは 1 つだけ。ビルドと同じくコンテナごとのプロセスに分ける必要がある。
- ARM64 WHP の資料が少ない。定義値は Windows SDK の WinHvPlatformDefs.h と QEMU の WHPX arm64 実装を参照する。
- ファイルの Linux メタデータ (uid/gid/mode/デバイス/シンボリックリンク) は NTFS 上にそのまま表せないので、索引 DB で持つ。
- 大文字小文字の区別: upper ディレクトリはディレクトリ単位の case-sensitive 属性を立てるか、ファイル名をエンコードする。
- 分離: dockless と同様に信頼できないイメージ用ではない (ホスト側プロセスはユーザー権限で動く)。将来 AppContainer で囲う。
