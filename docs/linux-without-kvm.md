# Linux で KVM を使わずに動かす

状態: 段階 0 から 3 までを x86-64 で実装した (`internal/vm/sysemu_linux*.go`)。設計は 2026-12-15、実装も同じ日。
arm64 は 2026-12-19 に実装した (`internal/vm/stub_linux_arm64.go`)。以下の説明は、「arm64」の節のほかは x86-64 のもの。
2026-12-18 に、ptrace の代わりにスタブの中で `SIGSYS` を受ける systrap を加え (`internal/vm/systrap_linux*`、下の「systrap」)、既定にした。
`/dev/kvm` を開けなければ自動で systrap になり、それも動かなければ ptrace になる。`BACON_BACKEND=systrap`、`ptrace`、`kvm` で 1 つに決められる。

Linux には、プロセスが出したシステムコールと例外を、別のプロセスが横取りする仕組みがある (ptrace、seccomp)。
これを使えば、`/dev/kvm` のない Linux でもコンテナを動かせる。gVisor がこの方式を持っている (ptrace と systrap)。

最初は x86-64 の Linux で作った。KVM 版がすでに動いているので、同じイメージと同じテストで比べられる。

## 目的

- `/dev/kvm` のない Linux で動かす。入れ子の仮想化のないクラウドの VM、CI のコンテナ、ARM64 の Windows の WSL2 (`/dev/kvm` がない) など。
- arm64 の Linux に対応する道にする。KVM の arm64 版には別の問題があり、後で別に作った ([DESIGN.md](../DESIGN.md) の「arm64」)。
- root も、`kvm` グループも要らないままにする。

しないこと:

- KVM 版を置き換えること。KVM が使える機械では KVM のほうが速いので、両方を持つ。
- macOS と Windows に持っていくこと。どちらにも、他のプロセスのシステムコールを横取りする仕組みがない。

## どこで役に立つか

Linux の普通の Docker (runc) は、namespace と cgroup でプロセスを分けるだけで、KVM を使わない。KVM のない機械でも、dockerd を動かせれば Docker は動く。gVisor (runsc) も KVM がなくても動く (既定の systrap)。ただ、gVisor は KVM がないから使うものではなく、runc より強く隔離するためのものである。どちらも dockerd か containerd と、入れるための root が要る。

だから、この方式で新しく動くようになるのは、「KVM がない」だけでなく「root もデーモンも持てない」場所である。

| 場所 | KVM | Docker | bacon (ptrace) |
|---|---|---|---|
| 入れ子の仮想化のないクラウドの VM (EC2 の普通のインスタンスなど) | ない | root があれば動く | 動く見込み。root なしで、Windows と macOS と同じ bacon として |
| WSL2 (arm64 の Windows、nested を切った x64) | ない | 動く (WSL2 の中で dockerd) | arm64 は動く。x64 は動く見込み |
| 共有サーバー、HPC (root なし、`kvm` グループなし) | 使えない | rootless Docker を管理者が許していれば | 動く見込み |
| CI のコンテナジョブ (privileged でない) | ない | 中では使えない | ptrace が塞がれていなければ動く |
| Cloud Run 第 2 世代、Fargate | ない | 使えない (特権がない) | 試していない (下の「分かっていないこと」) |
| Cloud Run 第 1 世代、GKE Sandbox (gVisor の上) | ない | 使えない | 怪しい (gVisor の ptrace が `PTRACE_SYSEMU` などに対応しているか) |
| Lambda | ない | 使えない | 難しい (ptrace が塞がれている見込み) |

WSL2 では Docker はすでに使える。そこでの意味は、bacon が Windows と macOS と同じ動き (フォーク、OpenTelemetry など) をすることである。

## Linux の仕組み

| 仕組み | すること | 権限 | 対応 |
|---|---|---|---|
| ptrace (`PTRACE_SYSEMU`) | 子がシステムコールを呼ぶと、実行せずに止まる。親がレジスタを読み書きして続ける。子への信号も親が先に受け取る | 自分の子なら要らない。`kernel.yama.ptrace_scope` が 3 だと使えない | x86-64、arm64 (Linux 5.3 以降) |
| seccomp (`SECCOMP_RET_TRAP`) | フィルターに合うシステムコールを実行せず、同じスレッドに `SIGSYS` を送る | `no_new_privs` を立てれば要らない | x86-64、arm64 |
| Syscall User Dispatch | 決めた範囲の外のコードが呼んだシステムコールを、`SIGSYS` にする (Wine のためのもの) | 要らない | x86 (Linux 5.11 以降)。arm64 は調べていない |

ptrace だけで作った。単純で、止まった相手の状態をすべて親が持てるからである。速くするときに、`SIGSYS` を使う方式に進む (「速くする」)。

## いまの作りとの対応

`internal/vm` の外側はほとんど変えていない。`internal/kernel` と `internal/mm` から見えるもの (`Machine`、`VCPU`、`Trap`、`PhysMem`) を、もう 1 つの実装で満たす。`hv_linux_amd64.go` の各メソッドは、`Machine.se` / `VCPU.stub` があれば `se*` の版に渡す。

| `internal/vm` のもの | KVM | KVM なし |
|---|---|---|
| ゲストの物理メモリ (`PhysMem`) | ホストのメモリをメモリスロットにする | memfd に置く (`PhysMem.ram`)。bacon は今までどおり自分にも写す |
| アドレス空間 (`mm.AddressSpace` のページテーブル) | CR3 に入れると CPU が使う | bacon が持つ表のまま。**スタブ**のマッピングは、その表の写し (TLB にあたる) |
| 仮想プロセッサー (`VCPU`、`vpPool`) | KVM の vCPU | OS スレッドごとのスタブプロセス (下) |
| `VCPU.Run` | `KVM_RUN` | レジスタを入れて `PTRACE_SYSEMU` で続け、`wait4` で止まるのを待つ |
| `Trap` (システムコール) | LSTAR のスタブが `out` で出る | `PTRACE_SYSEMU` の停止 |
| `Trap` (ページフォルトなど) | IDT のスタブが `out` で出る | `SIGSEGV`、`SIGILL`、`SIGFPE`、`SIGTRAP`、`SIGBUS` が届く前の停止 |
| `VCPU.SetRoot` | CR3 を替える | 次の `Run` でスタブのマッピングを全部消す |
| TLB のフラッシュ (`Run` の `flush`、`FlushGen`) | `mov cr3` | 変わった範囲だけスタブから消す (`VCPU.TLB`、下) |
| キャンセル | `immediate_exit` と `SIGURG` | スタブに `SIGUSR1` を送る |
| ring 0 のスタブ (`internal/amd64/stub.go`) | 要る | 要らない |

ゲストのメモリを bacon が読み書きする道 (`CopyIn`、`CopyOut`) は変わらない。bacon は物理メモリの全部を自分に写していて、自分のページテーブルをたどって読む。ptrace で相手のメモリを読む必要はない。

## 構成

```
 bacon (コンテナごとの子プロセス、Go)
 ├ kernel、mm、vfs …            今までどおり
 └ vm (KVM なし)
     ├ PhysMem ─── memfd ──────────────┐ 同じページを写す
     ├ ゲストのスレッド 1 (OS スレッドに固定) │
     │   └ ptrace ─► スタブ ◄─────────────┤  ゲストのコードはここで動く
     └ ゲストのスレッド 2                   │
         └ ptrace ─► スタブ ◄─────────────┘
```

### スタブ

スタブは、ゲストのコードを動かすためだけのプロセスである。自分のコードはほとんど持たない。

- **OS スレッドごとに 1 つ**作る (設計では「VP ごと、アドレス空間ごと」だった)。
  - ptrace の操作は、追跡を始めた **OS スレッド**からしかできない。VP は持ち主のスレッドが変わる (`Park`、終わったスレッドの VP を次のスレッドが取る) ので、VP にスタブを付けると受け渡しが要る。一方、ゲストのスレッドは一生 OS スレッドに固定されている (`kernel.Thread.run` の `LockOSThread`)。そこでスタブを OS スレッドに付け、VP を取ったスレッドは自分のスタブを使う。`cancelVP` のために、VP ごとに今のスタブを覚えておく。
  - スタブは別のゲストのスレッドに使い回されることがある (Go が OS スレッドを使い回すため)。前に使ったスレッド (`VCPU`) かアドレス空間が違えば、マッピングを全部消してから始める。
  - スタブの数は、ゲストのスレッドが一度に最も多かったときの数になる。`threads.c` の 300 スレッドでも問題はなかった。
  - スレッド番号が使い回されたとき (前のスレッドが終わってスタブも死んでいる) は、`bind` でレジスタを読めないので作り直す。
- **作り方**: 1 ページの静的な ELF (`seImage`) を memfd に書き、読み取り専用で開き直して実行する (書き込める fd があると execve が断る)。Go のランタイムをスタブに入れないため。`syscall.SysProcAttr{Ptrace: true}` で、子は `exec` の直後に止まる。`PTRACE_O_EXITKILL` と `Pdeathsig` で、追跡するスレッドが死んだらスタブも死ぬ。
- **中身を空にする**: ELF の中の `syscall` 命令で、信号のマスクを空にし、ELF 自身を**踏み台**として `0x7FFF_FFFF_E000` (プロセスが持てる最後のページ) に写し、seccomp のフィルターを入れる。最後に踏み台から `munmap(0, 踏み台)` を実行して、ELF、スタック、vDSO、vvar を消す。残るのは踏み台と vsyscall だけである。
- **スタブに実際のシステムコールを実行させる方法** (`seStub.call`): 親がレジスタを書き換えて踏み台を指し、`PTRACE_SYSCALL` で続け、入口と出口の停止を `PTRACE_GET_SYSCALL_INFO` で見分けて、出口で結果を読む。ゲストのシステムコールの入口 (SYSEMU) で止まっていたときは、先にそのシステムコールの出口で 1 回止まる (カーネルは続けるときの要求で出口の報告を決めるため)。これも読み飛ばす。`mmap` と `munmap` に使う。

### システムコール

ゲストのコードは、必ず `PTRACE_SYSEMU` で続ける。こうすると、どこにある `syscall` 命令も実行されずに止まる。`PTRACE_O_TRACESYSGOOD` で、この停止は信号の `SIGTRAP` と区別できる。

1. スタブが止まる。親は `PTRACE_GETREGSET` (`NT_PRSTATUS`) で番号 (`orig_rax`) と引数を読み、`Trap{Kind: TrapSyscall}` を返す。RIP は命令の後、RCX と R11 は SYSCALL 命令が書いた値なので、KVM 版と同じ形の `Trap` になる。
2. bacon が処理する (今までどおり)。
3. `ReturnSyscall` は `rax`、`rip`、`rcx`、`r11` を入れる。次の `Run` が `PTRACE_SETREGSET` と `PTRACE_SYSEMU` で続ける。

レジスタを書くときは、いつも `orig_rax` を -1 にする。システムコールの途中だとカーネルが思うと、戻る途中で信号が来たときに「再開」のために `rax` と `rip` を書き換えることがあるからである。

### 例外

ゲストのコードが起こした例外は、スタブへの信号になる。ptrace で追跡していると、信号が届く前にスタブが止まり、親に知らされる。親は `PTRACE_GETSIGINFO` でアドレスと種類を読み、信号そのものは捨てる (ゲストに見せる信号は、今までどおり bacon が自分で作る)。信号から x86 の例外番号とエラーコードを作り、KVM 版と同じ `decode` に渡す。

| 信号 | `Trap` |
|---|---|
| `SIGSEGV` (`SEGV_MAPERR`、`SEGV_ACCERR`) | スタブに写せば済むなら写して続ける。そうでなければ `TrapPageFault` |
| `SIGSEGV` (それ以外、`SI_KERNEL` など) | `TrapSegv` (#GP として) |
| `SIGILL` | `TrapIllegal` |
| `SIGFPE` | `TrapFPE`。`si_code` はホストの値をそのまま使う |
| `SIGTRAP` | `TrapBreakpoint`。`SI_KERNEL` なら `int3` (RIP を 1 戻す) |
| `SIGBUS` | `BUS_ADRALN` なら `TrapAlignment`。それ以外は bacon の誤りとしてエラー |

`SIGSEGV` では、読み込みか書き込みかが siginfo からは分からない (エラーコードは、信号を受ける処理の中でしか見えない)。そこで、スタブに何を写してあるかから決める (`seFault`)。

- そのページをまだ写していない: フォルトのページが RIP のページなら実行、そうでなければ読み込みとする。ページテーブルがそれを許せば、エントリの権限のとおりに写して続ける (bacon には戻らない)。本当は書き込みだったなら、もう一度フォルトする。
- 実行権なしで写してあり、アドレスが RIP から 15 バイト以内: 実行とする (ページをまたぐ命令)。
- 読み取り専用で写してある: 書き込みとする (コピーオンライトなど)。
- 書き込める形で写してある: 起きないはず。`TrapSegv` にする。

ページテーブルが許さなければ `TrapPageFault` を返し、`mm.HandleFault` が直す。次の `Run` でもう一度フォルトし、今度は写せる。

### メモリ

- `PhysMem` を memfd の上に置く (`seRAM`)。チャンクを使い始めるとき、bacon 自身はその範囲を `MAP_SHARED` で同じアドレスに写すので、`internal/mm` から見たメモリは変わらない。チャンクを返すときは `fallocate` で穴をあける。
- スタブへの写し方: ページテーブルのエントリ 1 つが、`mmap(仮想アドレス, 4096, 権限, MAP_SHARED|MAP_FIXED, memfd, 物理アドレス - RAMBase)` 1 回にあたる。前後 16 ページまでのうち、ページテーブルにあって同じ権限で物理アドレスが続いているものはまとめて写す。ファイルのページはページキャッシュからばらばらに来るので、まとまることは少ない。
- フラッシュ: 設計では全部消すつもりだったが、それでは遅すぎた (下の「速さ」)。そこで `mm.AddressSpace` が、最近 64 回の無効化の範囲を覚えておく (`tlbLog`、`Invalidated`)。カーネルは `SetRoot` と一緒に `VCPU.TLB` にアドレス空間を渡し、スタブは前に追いついた世代からの範囲だけを `munmap` する。範囲が分からないとき (ログからあふれた、チェックポイントから戻した) と 16 範囲を超えるときは全部消す。KVM と WHP は `TLB` を使わない。
- fork: 親のアドレス空間は全体を無効化する (書き込めるページを読み取り専用にするため)。子のアドレス空間は空の状態から始まる。
- exec: アドレス空間が替わるので、次の `Run` でスタブのマッピングを全部消す。

**気になる点**: Linux は、1 プロセスのマッピングの数を `vm.max_map_count` (既定は 65530) までに制限している。物理アドレスが続いていないページは、1 ページが 1 つのマッピングになる。まだ当たっていないが、大きなプロセスでは当たりうる。当たったら写した量に上限を付けて古いものから消す。

### レジスタ

- 汎用レジスタ、`fs_base`、`gs_base` は `PTRACE_GETREGSET` / `PTRACE_SETREGSET` (`NT_PRSTATUS`) で読み書きする。止まるたびに 1 回読み、変えたときだけ続ける前に 1 回書く。`arch_prctl` は値をここに入れるだけになる。
- ベクトルレジスタは `GetRegs` と `SetRegs` のとき (信号、Park、fork) だけ読み書きする。ホストに AVX があれば `PTRACE_GETREGSET` / `PTRACE_SETREGSET` の `NT_X86_XSTATE` (XSAVE の形。`Regs.GetXsave`、`PutXsave`)、なければ `PTRACE_GETFPREGS` / `PTRACE_SETFPREGS` (FXSAVE の形) で。カーネルは全体の大きさの XSAVE の像しか受け取らないので、書く前に一度読む。`Regs` にない成分 (AVX-512 など) は書き換えずにスタブに残す。

### キャンセル

動いている VP を止めるには、その VP を今持っているスタブに `SIGUSR1` を送る。スタブは信号が届く前に止まり、VP のスレッドの `wait4` が返る。VP は信号を捨て、`ErrCanceled` を返す。止まっている間に届いた信号は次に続けたときに効くので、次の `Run` がすぐに `ErrCanceled` で戻る (KVM の `immediate_exit` と同じ)。bacon のシステムコールの途中に届いたときは覚えておき、その `Run` を `ErrCanceled` で終える。

### ゲストから見える違い

- **CPUID**: KVM 版は、ゲストに見せる CPUID を bacon が決めている (AVX-512、AMX、AVX10、APX を隠し、`NoAVX` なら AVX も隠す)。systrap のスタブは、CPU が許せば (`cpuid_fault`。Intel は Ivy Bridge から、AMD は最近のもの) `arch_prctl(ARCH_SET_CPUID, 0)` で CPUID を例外にし、bacon が同じ規則で答える (`internal/vm/cpuid_linux_amd64.go`、`hideVector`)。`Config.NoAVX` も効く。ただし XCR0 はホストのままなので、XSAVE の葉 (0xD) はホストの値を返す。glibc の動的リンカーはその大きさで XSAVEC の置き場所を取るので、隠すと溢れる。CPUID を例外にできない CPU と ptrace の方式では、CPUID はホストでそのまま実行され、`Machine.HasAVX` はホストのとおりになる。`TestX64CPUIDTellsTheTruth` はそのときだけ飛ばす。
- **AVX-512**: CPUID を例外にできれば隠れるので、ゲストは使わない (glibc も x86-64-v3 を選ぶ)。できないときは、ホストにあればゲストも使う。しかし `Regs` は YMM までしか持たないので、bacon が作る信号の枠にも、fork や clone で写すレジスタにも、ZMM の上半分、ZMM16〜31、マスクレジスタは入らない。同じスレッドの中ではスタブに残るので普段は困らないが、信号ハンドラがそれらを壊すと、戻った先では壊れたままになる。
- **ページフォルトのエラーコード**: 写していないページへの書き込みは、読み込みとして報告される (上)。`mm` が直せない場合 (どこにも写っていないアドレス) はそのまま `SIGSEGV` になり、sigcontext の `err` に書き込みのビットが立たない。`stress.c` の「segv: trapno/err」はこのため失敗する。
- **`int 0x80`**: `PTRACE_SYSEMU` では `syscall` と同じように止まり、区別していない。64 ビットのシステムコールとして処理される (KVM 版では #GP になる)。
- **vsyscall**: 固定アドレス (`0xffffffffff600000`) の呼び出しは、ホストのカーネルがエミュレートしようとし、seccomp のフィルターでスタブが殺される。KVM 版ではページフォルトになる。
- **時刻**: `rdtsc` はそのまま実行される。
- **アドレスの広さ**: ゲストは踏み台のページ (`0x7FFF_FFFF_E000`) を使えない。そこへのアクセスは `SIGSEGV` になる。

### 共有ページキャッシュ

`internal/pcache` の memfd を、RAM とは別の記述子 (`seFDShared`) でスタブに渡し、そのページを直接写す (`seShared`)。物理アドレスの上では、KVM と同じく RAM の後ろに置く。記述子は `/proc/self/fd` から読み取り専用で開き直したものなので、スタブが乗っ取られても、ほかのコンテナと共有するページには書けない。3 つの方式 (x86-64 の ptrace と systrap、arm64) に共通である。WSL2 (arm64) で Python を動かすと、コンテナ 1 個の使うメモリが 16.6 MB から 10.4 MB になった。起動の速さは変わらない。x86-64 は CI のテスト (`TestSharedExec`) だけが頼りで、手元では測っていない。

### まだないもの

- **ホストのウィンドウ** (GPU のメモリ): それぞれ別のファイル (共有メモリか dma-buf)。スタブは写すたびに記述子を Unix ソケットで受け取り、写したら閉じる (`sewindow_linux.go`、[gpu.md](gpu.md))。
- **チェックポイントからの読み込み** (`commitFile`): ファイルを `MAP_PRIVATE` で写すと他のプロセスから見えないので、使わずに読み込む。

## systrap

ptrace の方式は、システムコールのたびにスタブが止まり、bacon が `wait4` で起き、`PTRACE_GETREGSET` と `PTRACE_SETREGSET` で読み書きし、`SIGCHLD` も届く。1 往復に 6 µs かかった。systrap は gVisor の同じ名前の方式と同じ形で、止まる代わりにスタブの中の信号ハンドラが共有メモリで bacon と待ち合わせる。

### 仕組み

- スタブの seccomp のフィルターは、コードのページ以外から呼ばれたシステムコールをすべて `SECCOMP_RET_TRAP` にする。カーネルはシステムコールを戻し (`rax` は番号のまま、`rip` は命令の後)、`SIGSYS` を送る。ページフォルトなどの例外も、ふつうの信号になる。
- 信号ハンドラ (`systrap_linux_amd64.s`) は代わりのスタックで動く。代わりのスタックと制御のページは bacon と共有する memfd である。ハンドラは制御のページの状態を「止まった」にして、bacon が「済んだ」にするまで待ち、`rt_sigreturn` で戻る。bacon は信号の枠の `sigcontext` を直接読み書きする。浮動小数点のレジスタも枠の XSAVE の像である。FS と GS のベースは `RDFSBASE` などで制御のページを通す (使えない CPU では `arch_prctl`)。
- 待ち合わせは、どちらの側もしばらく (30 µs ほど) 回ってから futex で眠る。この機械では、別のコアで眠っているスレッドを futex で起こすのに 4〜5 µs かかる。眠るだけでは ptrace と変わらない (試作で 4.4〜5.7 µs)。
- ページフォルトのエラーコードが `sigcontext` にあるので、読み込みか書き込みかが分かる。ptrace の方式の「ゲストから見える違い」のうち、ページフォルトのエラーコードの件はなくなる。
- スタブは、自分の実行ファイルの中のコードで自分を整える (コードのページと共有メモリを写す、信号ハンドラを入れる、ほかのマッピングを消す、フィルターを入れる、手伝いのスレッドを作る) 。整え終わると `int3` で止まり、その枠を最初のゲストの枠にする。ptrace は使わないので、`ptrace_scope` が 3 でも、ptrace を塞いだコンテナの中でも動くはずである (試していない)。
- スタブの起動には fork と exec で 0.5 ms かかる。アドレス空間ができるたび (fork、exec) に 1 つ要るので、各マシンが 4 つ起動しておく。

### ゲストから守る

ゲストのコードとハンドラは同じプロセスにいる。ゲストはハンドラのコードに飛び込めるし、共有メモリも書ける。だから、スタブが言うことは何も信じない。特に「止まった」は偽れる。ゲストは状態を「止まった」にして、そのまま動き続けられる。

ptrace の方式のように、止まっているスタブのマッピングを次の `Run` まで消さずにおくと、偽って動き続けるスタブは、解放されて同じコンテナの別のプロセスに渡ったページを読み書きできてしまう。そこで gVisor と同じく、次のようにする。

- スタブはアドレス空間ごとにあり (`stSpace`)、ほかのアドレス空間には使い回さない。アドレス空間が解放されると殺す。
- `mm` がマッピングを消すか狭めるたびに (`mm.AddressSpace.Watch`)、ページを再利用できるようになる前に、そのアドレス空間のすべてのスタブから、動いていてもいなくても消す。スタブが止まっていることには頼らない (`TestSystrapForgedStop`)。
- マッピングを作るのも消すのも、ゲストのコードを動かさない手伝いのスレッドだけである。指示は、スタブからは読むことしかできないページに bacon が書く。済んだことは、手伝いのスレッドが書くパイプの 1 バイトで知る。ゲストのスレッドのフィルターは `write` を通さないので、偽れない。手伝いのスレッドが共有メモリに残す結果は、目安にしか使わない。
- ゲストのスレッドのフィルターは、コードのページからの `futex`、`rt_sigreturn`、`arch_prctl` だけを通す (ハンドラが使う)。どれも自分のスレッドにしか効かない。`mmap` などをコードのページから呼んでも、ゲストのシステムコールとして bacon に届く (`TestSystrapStubSyscall`)。手伝いのスレッドのフィルターは、コードのページからなら何でも通すが、手伝いのスレッドのレジスタとコードにゲストは触れない。
- 偽ったスタブにできるのは、自分のスレッドのレジスタを偽ることと、キャンセルの信号を塞ぐことである。キャンセルから 10 秒たっても止まらないスタブは殺す。

### 速さ

同じ機械で、`alpine:3.20` のコンテナの中で測った (各 3 回の最も速いもの、コンテナの起動を含む)。gvx は gVisor の Sentry を移した実装で、比べるために測った。

| 測ったもの | KVM | ptrace | systrap | gvx (KVM) | gvx (systrap) |
|---|---|---|---|---|---|
| vm の往復だけ (`BenchmarkX64Syscall`) | 5.2 µs | 5.8 µs | 1.5 µs | | |
| `dd bs=1` で 100 万回のシステムコール | 6.97 s | 6.15 s | 1.73 s | 1.28 s | 2.18 s |
| awk で 200 万行を作って `sort -n` | 32.3 s | 22.2 s | 12.1 s | 12.4 s | 14.6 s |
| `/bin/true` を 200 回 | 0.36 s | 1.03 s | 0.48 s | 0.40 s | 0.38 s |
| 小さなファイル 2000 個 | 0.95 s | 0.83 s | 0.65 s | 0.30 s | 0.18 s |
| 計算だけ (awk のループ) | 8.32 s | 8.42 s | 8.36 s | 8.33 s | 8.40 s |
| `gcc -O2 stress.c` (3 回の最も速いもの) | 0.27 s | | 0.24 s | | |

systrap では `testdata/x64` の `stress.c` がすべて通る (ptrace の方式で失敗する「segv: trapno/err」も)。`avx.c` の「cpuid: avx needs osxsave」は、CPUID を例外にできない CPU と ptrace の方式では、CPUID がホストのものなので失敗する。

gvx の KVM が速いのは、Sentry を VM の中で動かし、システムコールのたびに VM から出ないからである。bacon の KVM は出るたびに IBPB を払う。

## 安全

KVM 版では、ゲストのコードは VM の中にいて、ホストのシステムコールを呼ぶ方法がない。こちらでは、ゲストのコードはホストの普通のプロセスとして動く。守りは次の 2 つである。

1. ゲストのコードは必ず `PTRACE_SYSEMU` で動かすので、システムコールは 1 つも実行されない。seccomp も、SYSEMU で止まったシステムコールには働かない (ptrace の後に調べるため)。
2. それでも実行されてしまった場合に備えて、スタブに seccomp のフィルターを入れる (`seFilter`)。命令のアドレスが踏み台のときの `mmap`、`munmap`、`mprotect` だけを通し、それ以外はプロセスを殺す。

ゲストが踏み台に飛び込んでも、`PTRACE_SYSEMU` で動いている間は実行されない。踏み台が本当にシステムコールを実行するのは、親が `PTRACE_SYSCALL` で続けたときだけである。スタブが持つ fd は、実行ファイル (読み取り専用) とゲストの RAM の 2 つだけである。

VM の境界がない分、守りは KVM 版より薄い。ホストのカーネルの ptrace と seccomp に誤りがあれば、ゲストがホストの権限で動く。gVisor の KVM なしの方式と同じ前提である。

## 速さ

AMD Ryzen AI 9 365 (Zen 5)、Linux 7.3。この機械は VM から出るたびに IBPB が入る (VMScape、SRSO) ので、KVM のほうも遅めである。

| 測ったもの | KVM | ptrace |
|---|---|---|
| システムコール 1 回 (`BenchmarkX64Syscall`) | 7.2 µs | 9.7 µs |
| sh で `/bin/true` を 200 回などの短いスクリプト | 1.1 s | 1.7 s |
| `sort -n` 200 万行 | 1.23 s | 1.20 s |
| `apk add gcc musl-dev` (ほとんどがダウンロード) | 7.3 s | 7.1 s |
| `gcc -O2 stress.c` | 0.45 s | 0.69 s |

最初はフラッシュのたびにスタブのマッピングを全部消していた。`mm` はコピーオンライトを 1 回直すごとに TLB の世代を上げるので、gcc の 1 回のコンパイルで 1 万回のフラッシュと 146 万回のフォルト (そのほとんどがページテーブルにすでにあるページ) が起き、7 秒かかった。範囲だけ消すようにして、フォルトは 4.6 万回、0.69 秒になった。

### 速くする

まだ遅い所を直す道。どれも、測って決める。

- **fork**: 親のアドレス空間を全部無効化するので、fork のたびに親が全部写し直す。読み取り専用にしたページの範囲だけを記録すれば減る。
- **スタブの中で受ける**: 済 (上の「systrap」)。
- **スタブの起動**: systrap ではアドレス空間ごとに 0.5 ms かかり、fork と exec の多い負荷では KVM より遅い。起動を並べるか、整ったスタブから fork する (gVisor はそうしている)。
- **`mmap` をまとめる**: 写す指示を共有メモリに並べ、スタブの中の小さなループに実行させる。ファイルのページのようにばらばらなページを、1 回の往復で写せる。
- **`SIGCHLD`**: スタブが止まるたびに bacon に `SIGCHLD` が届き、Go の信号処理が走る。

## 段階

| 段階 | 内容 | 状態 |
|---|---|---|
| 0 | 試作。スタブを作り、`PTRACE_SYSEMU` でシステムコールを受け、memfd のページを写す | 済 (試作を飛ばして直接入れた) |
| 1 | `internal/vm` の実装として入れる。スレッド 1 本、アドレス空間 1 つ | 済。`TestX64Syscalls`、`TestX64Cancel` |
| 2 | fork、exec、スレッド、信号、キャンセル | 済。`bacon run alpine sh` でパイプ、fork、信号 |
| 3 | 残りのテスト | 済。`BACON_BACKEND=ptrace go test ./...` がすべて通る。`testdata/x64` は「segv: trapno/err」を除いて通る |
| 4 | 測って、遅い所を「速くする」の方法で直す | フラッシュの範囲と、systrap が済。`BACON_BACKEND=systrap go test ./...` がすべて通る |
| 5 | arm64 | 済 (下の「arm64」)。WSL2 で `go test ./...` がすべて通る |

## arm64

`internal/vm/stub_linux_arm64.go`。x86-64 の版 (`sysemu_linux.go`) を移したのではなく、macOS と Windows のスタブと同じ形にした。レジスタはインタープリター (`interp_arm64.go`) の CPU に置き、スタブがそれを動かす。メモリの写し方とフォルトの扱いは `stub_arm64.go` を使う。スタブの実行ファイル、memfd の RAM、ptrace の呼び出しは x86-64 と共通 (`sestub_linux.go`)。`/dev/kvm` が使えないときにこれを使う (KVM 版は `hv_linux_arm64.go`)。`BACON_BACKEND=interp` で全部を解釈実行する。

x86-64 と違うところ:

- **システムコールは seccomp の `SECCOMP_RET_TRACE` で受ける。** arm64 の Linux は、`PTRACE_SYSEMU` の停止で x7 を 0 に見せ、続けるときに元の値に戻す。fork のときに x7 を写せず、信号からの復帰で x7 を戻せない。seccomp の停止ではそうならない。ゲストのシステムコールは番号を -1 にして飛ばし (`NT_ARM_SYSTEM_CALL`)、bacon 自身の mmap などだけを通す。どちらかは bacon の状態で決まるので、ゲストが踏み台に飛んでも実行されない (`TestPtraceTrampoline`)。
- **ポインター認証 (PAC) を切る。** 鍵はプロセスごとに違うので、あるスタブで署名した戻りアドレスは、fork した子のスタブでは検証に失敗する。`PR_PAC_SET_ENABLED_KEYS` で切ると、`PACIASP` と `AUTIASP` は何もしない。
- **命令キャッシュ。** bacon が書いたコードをスタブに実行可能で写す前に、キャッシュをそろえる (`arm64.SyncICache`)。
- **コードは書き換えない。** macOS と Windows のスタブと違い、`svc` も `TPIDR_EL0` もそのまま動き、書き込めて実行できるページ (JIT) も直接動く。
- ゲストに見せる CPU の機能 (HWCAP) は、インタープリターが解釈できるもの (AES、SHA、PMULL、FP16、DotProd などを含む) のうち、ホストの CPU が持つものだけである。Raspberry Pi 4 のように暗号の命令やアトミック命令 (LSE) がない CPU では、それを見せない。`BACON_BACKEND=interp` ならホストの CPU に関係なくすべて見せる。

4 KB ページと 48 ビットのアドレスのカーネルが要る。

確かめたもの: Snapdragon X2 の Windows 11 の WSL2 (Ubuntu 26.04、カーネル 6.18、`/dev/kvm` なし) で、すべてのパッケージのテスト、alpine、debian (apt、fork 200 回)、node (JIT、worker)、python (スレッド、multiprocessing)、redis-benchmark。

速さ: `os.getppid()` は Python から 1 回 5〜30 µs。bacon のスレッドとスタブが同じコアにいれば 5 µs (`taskset` で 1 つのコアに固定するといつもこう)、別のコアなら 30 µs で、どちらになるかはホストのスケジューラーしだい。スタブを bacon のスレッドと同じコアに寄せれば速くなる見込みだが、まだしていない。systrap は x86-64 だけにある。

コンテナの閉じ込め (`internal/lockdown`) は、WSL2 のこのカーネル (Landlock ABI 7) でも掛かる。以前は「operation not supported」の警告が出て掛からなかったが、カーネルではなく bacon の側の問題だった ([DESIGN.md](../DESIGN.md) の「閉じ込め」)。seccomp のフィルターも掛かる。この中でゲストの `strace`、`gdb`、`process_vm_readv` が動くことも確かめた。

## 分かっていないこと

- **`vm.max_map_count`** に当たるまでの量 (上の「メモリ」)。
- **`ptrace_scope` が 3 の機械**と、ptrace を塞いだコンテナの中では動かない。seccomp の方式だけで動かせるかは、段階 4 で考える。
- **Cloud Run**: 第 2 世代 (`--execution-environment gen2`、Jobs は既定) は microVM の中の本物の Linux カーネルなので、動く見込みがある。ptrace が seccomp で塞がれていないか、`ptrace_scope` がいくつかを、`BACON_BACKEND=ptrace bacon run alpine true` で確かめる。失敗すれば、スタブの起動、seccomp の設定、`PTRACE_SYSEMU` のどこで止まったかがエラーに出る。第 1 世代は gVisor の上なので、gVisor が `PTRACE_SYSEMU`、`PTRACE_GET_SYSCALL_INFO`、命令のアドレスを見る seccomp のフィルターに対応しているかによる。Fargate (`SYS_PTRACE` を足す) も同じように確かめる。

## 参考

- gVisor の platform (ptrace、systrap、KVM): 同じ問題への答えが 3 つ並んでいる。スタブ、踏み台、メモリを memfd から写すやり方は、ここから借りている。
- [DESIGN.md](../DESIGN.md) の「Linux (KVM)」: KVM 版の作り。
