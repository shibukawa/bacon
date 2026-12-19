# `.local` の名前解決、HTTPS 証明書、設定画面

状態: 調査日は 2026-12-14。そのあと Windows と macOS で実装した（`internal/localnames`、3.4）。2026-12-19 に Linux（systemd 258 以降）でも実装した（4.8）。

調査したときの名前は tct（`.tct.local`）だった。この記録では今の名前の bacon（`.bacon.local`）に直してある。

## OS ごとの状況

| OS | 方式 | 確かめたこと | 残っていること |
|---|---|---|---|
| Windows | NRPT `.bacon.local → 127.0.0.2`、`127.0.0.2:53` で待ち受け。A の答えとルーターの待ち受けも `127.0.0.2` にする（2.3） | 実装したもので、設定画面からの有効化と無効化（UAC）。NRPT から `127.0.0.2` に届き、`Resolve-DnsName`、curl.exe、Go、PowerShell、Chrome、Edge で開けた。kiri と同時に動いた（2.6） | サーバーが止まっているとき、グループポリシーのある機械（2.4） |
| macOS | `/etc/resolver/bacon.local`、`127.0.0.1:15353` で待ち受け。ルーターは `*:80` と `*:443`（3.4） | OS の resolver、curl、Go、Safari。実装したもので、設定画面からの有効化と無効化（3.4） | Chrome、サーバーが止まっているとき、再起動のあと（3.3） |
| Linux（KVM） | systemd-resolved に `~bacon.local` を登録、`127.0.0.1:<53 以外>` で待ち受け。登録の方法は systemd の版で変わる（4.3、4.4） | VM の中で、glibc、curl、Go、Chrome、Firefox。止まっているとき、再起動のあと、消したあと | 実機での確認、`pkexec` からの登録、80 番と 443 番をどうするか、systemd-resolved のない構成（4.7） |

HTTPS 証明書（6）:

| OS | 確かめたこと | 残っていること |
|---|---|---|
| Windows | 実装したもので、ユーザーのストアへの登録と削除（管理者は要らず、Windows が確認する）。curl.exe（`--ssl-no-revoke` なし）、Go、PowerShell、Chrome、Edge（2.6） | Node の `--use-system-ca`、Firefox、ブラウザが名前制約を守るか（6.5） |
| macOS | 実装したもので、ログインキーチェーンの信頼設定への登録と削除。macOS の curl、Go、Node（CA のファイルを渡して）（3.4） | Safari、Chrome、Firefox |
| Linux | VM の中で、信頼ストアへの登録と削除（システムのストア、Chrome、Firefox）。証明書の形（名前制約、名前ごとの発行、ワイルドカード）を curl、Go、Python、Node、Chrome、Firefox で（6.6） | 実機と画面のあるブラウザ、`certutil` がないとき、ほかのディストリビューション（6.7） |

## 1. 要件

### 1.1 `.bacon.local` の名前で開発用のサービスを開けるようにする

- `*.bacon.local` のどの名前にも、この機械のループバックのアドレスを 1 つ返す（Windows は `127.0.0.2`、macOS は `127.0.0.1`。理由は 2.3）。あとは HTTP ルーターが Host ヘッダで振り分ける。
- Windows と macOS の両方で、OS 標準の名前解決とブラウザから引けるようにする。
- 先に入っている kiri（`*.kiri.local`）と共存させる。
- 管理者権限が要るのは、最初の 1 回の登録だけにする。DNS サーバー本体は、管理者ではない普通のプロセスとして動かす。

### 1.2 設定画面

今の画面には通信モニターしかない。次の機能をそれぞれ有効・無効に切り替える設定画面を作る。

| 機能 | 有効・無効を切り替えたときにすること | 管理者権限 |
|---|---|---|
| 通信モニター | 今ある機能。表示・記録を止めるか動かすか | 要らない |
| Docker エイリアス | コンテナに名前（`<name>.bacon.local` など）を作るか消すか | 要らない見込み（Docker の API を使う） |
| DNS（`.bacon.local`） | OS に規則を登録するか消すか。内蔵の DNS サーバーを動かすか止めるか | 登録と削除のときだけ要る |
| HTTPS 証明書 | ローカル CA を作り、OS の信頼ストアに入れるか外すか。`*.bacon.local` の証明書を出すか | 信頼ストアに入れるときと外すときに要る |

設定画面に求めること:

- 機能ごとに、今の状態（有効か、無効か、管理者の操作を待っているか、エラーか）を出す。
- 管理者権限が要る操作は、それと分かるようにする（Windows は UAC、macOS は認証のダイアログ）。そのうえで、管理者として実行する補助の手順（kiri の `kiri-admin.ps1 -Dns` にあたるもの）を呼ぶ。
- 無効にするときは、OS に登録したもの（NRPT の規則、`/etc/resolver` のファイル、信頼ストアの CA）をきれいに消す。
- 設定を保存し、次に起動したときも同じ状態に戻す。

## 2. 調査結果: Windows（kiri が入っている機械で試した）

### 2.1 kiri の仕組み

- 管理者で 1 回だけ `kiri-admin.ps1 -Dns` を実行し、NRPT に「`.kiri.local` は `127.0.0.1` に問い合わせる」規則を登録している。
- `kiri-win.exe` は管理者ではない普通のプロセスとして、`127.0.0.1:53` で DNS を待ち受けている。`.kiri.local` の下のどの名前にも `127.0.0.1` を返し、あとは 80 番のルーターが Host ヘッダで振り分ける。
- mDNS は使っていない。NRPT が mDNS より先に効く。

### 2.2 NRPT 方式で引けるか

`nosuch-xyz.kiri.local` と、規則のない `nosuch-xyz.other.local` で比べた。

| 引き方 | `.kiri.local` | 規則なしの `.local` |
|---|---|---|
| Resolve-DnsName | 127.0.0.1 | 無い |
| getaddrinfo（.NET） | 127.0.0.1 | 無い |
| curl.exe | kiri から 404 が返る | — |
| Go の `net.LookupHost` | 127.0.0.1 | 無い |
| Chrome（ヘッドレス） | kiri のページが出る | 出ない |
| Edge（ヘッドレス） | kiri のページが出る | 出ない |

Chrome と Edge は独自の DNS を持っているが、NRPT の規則には従った。

### 2.3 kiri との共存

- NRPT にはポートを書けない。`127.0.0.1:53` は kiri が使っている。
- 管理者でなくても `127.0.0.2:53` を開けた。そこに問い合わせると `foo.bacon.local` に 127.0.0.1 が返った。
- そのため、bacon は `.bacon.local → 127.0.0.2` の規則にすれば共存できる見込み。
- **80 番と 443 番も kiri が使っている**。`127.0.0.1` と `::1` の 80 番と 443 番は、WSL の `wslrelay.exe` が待ち受けていて、kiri のルーターにつながっている。`*.bacon.local` に `127.0.0.1` を返すと、`http://foo.bacon.local/` は kiri のルーターに届く（`Host: foo.bacon.local` を `127.0.0.1:80` に送ると、kiri から 404 が返った）。
- 管理者でなくても `127.0.0.2:80` と `127.0.0.2:443` を開けた。`curl.exe -H "Host: foo.bacon.local" http://127.0.0.2/` は bacon の試験用のサーバーに届き、kiri は今までどおり `127.0.0.1:80` で答えた。
- Chrome と Edge（ヘッドレス）も、`127.0.0.2:80` のページを開けた。ただし、名前はブラウザのオプション（`--host-resolver-rules`）で `127.0.0.2` に向けた。NRPT を通した確認は 2.4 に残っている。
- そのため Windows では、DNS サーバーの待ち受けだけでなく、**A の答えとルーターの待ち受けも `127.0.0.2` にする**（5.1、5.2）。

### 2.4 Windows で残っている確認

- NRPT から `127.0.0.2` に問い合わせが届くか。規則の追加に管理者権限が要る。規則を足し、試験のあとで消すスクリプトを管理者として起動したが、UAC の確認に答えがなかったので、まだ試せていない。

  ```powershell
  # 試験用のサーバー（管理者でなくてよい）
  go run tools/dnsprobe/dns.go -addr 127.0.0.2:53 -a 127.0.0.2
  go run tools/dnsprobe/http.go -addr 127.0.0.2:80
  # 管理者で
  Add-DnsClientNrptRule -Namespace '.bacon.local' -NameServers '127.0.0.2' -Comment 'bacon probe (temporary)'
  # 後片付け（管理者で）
  Get-DnsClientNrptRule | ? Comment -eq 'bacon probe (temporary)' | Remove-DnsClientNrptRule -Force
  ```

- 規則を入れたうえで、2.2 と同じ表（Resolve-DnsName、getaddrinfo、curl.exe、Go、Chrome、Edge）を `.bacon.local` で埋める。
- bacon の DNS サーバーが止まっているときに、名前を引く側がどれだけ待たされるか。`127.0.0.2:53` に直接問い合わせたときは、すぐに失敗した（2.5）。NRPT を通したときも同じかは分からない。
- グループポリシーで NRPT の規則が配られている機械。そこではローカルの規則が無視される（2.5）。この機械では試せない。

### 2.5 追加の調査（管理者なしで確かめたこと）

機械は Windows 11 Home Insider Preview（10.0.29716、ARM64）。kiri、Tailscale、WSL が入っている。Chrome は 158、Edge は 160。

**NRPT の規則の置き場所**

- 規則の置き場所は 2 つある。ローカル（`HKLM\SYSTEM\CurrentControlSet\Services\Dnscache\Parameters\DnsPolicyConfig`）と、グループポリシー（`HKLM\SOFTWARE\Policies\Microsoft\Windows NT\DNSClient\DnsPolicyConfig`）である。
- この機械にはローカルのキーだけがある。そこに kiri の規則と Tailscale の規則（`.ts.net` と逆引き。`100.100.100.100` に向けている）が並んでいる。名前空間が違えば、他のアプリの規則と共存できる。
- Microsoft の資料（[Name Resolution Policy Table](https://learn.microsoft.com/en-us/windows-server/networking/dns/name-resolution-policy-table)）によると、ドメインのグループポリシーに NRPT の設定が 1 つでもあると、ローカルの設定はすべて無視される。Tailscale はその場合に、グループポリシーの側のキーにも規則を書いている（`net/dns/nrpt_windows.go`）。bacon はローカルにだけ書き、グループポリシーの側のキーがあるときは「この機械では DNS を有効にできない」と表示するのが単純である。
- 規則もレジストリのキーも、管理者でなくても読める（`Get-DnsClientNrptRule`）。設定画面は、今の状態を管理者権限なしで調べられる。
- `nslookup` は NRPT を見ない。`nslookup nosuch-xyz.kiri.local` は「無い」と答え、`Resolve-DnsName` は 127.0.0.1 を返した。確かめるときやサポートの手順では `Resolve-DnsName` を使う。

**ポート**

| 確かめたこと | 結果 |
|---|---|
| `127.0.0.2:53`（UDP と TCP）、`127.0.0.2:80`、`127.0.0.2:443` を管理者なしで開く | 開けた |
| ICS（`svchost` の SharedAccess）が `0.0.0.0:53`（UDP）を開いている状態で、`127.0.0.2:53` を開く | 開けた |
| 試験用の DNS サーバーが開いている `127.0.0.2:53` を、同じユーザーの別のソケットで開く（`SO_REUSEADDR` あり、なし） | どちらも断られた |
| 待ち受けのない `127.0.0.2:53` に直接問い合わせる | 1 ms で失敗した（接続を切られた）。ICS は答えなかった |
| 予約されたポートの範囲（`netsh int ipv4 show excludedportrange`） | 53、80、443 は入っていない |

**kiri の登録の手順（bacon の補助の手順の手本になる）**

- `kiri-admin.ps1 -Dns -Suffix kiri.local [-Off]` は、同じ名前空間の規則を消し、`-Off` でなければ規則を足し、最後に `Clear-DnsClientCache` を呼ぶ。2 回実行しても規則は 1 つである。
- 管理者の PowerShell に渡すのは、スクリプトのファイルと引数である。スクリプトの本文を符号化して渡す形は、Defender に止められたとスクリプトの注釈に書いてある。
- `kiri-win.exe` は、実行する前にスクリプトの SHA-256 を、ビルドしたときの値と比べる。

**bacon の今の実装**

- ホストの側の DNS サーバー、Host ヘッダで振り分けるルーター、設定画面、管理者として実行する補助の手順は、どれもまだない。
- コンテナの中の DNS サーバー（`internal/kernel/dns.go`、`127.0.0.11`）は、コンテナの名前に答え、それ以外を外の DNS サーバー（既定は `8.8.8.8` と `1.1.1.1`）に回す（調査のとき。今は `--dns` がなければホストの DNS サーバーに名前のドメインで選んで回し、`8.8.8.8` と `1.1.1.1` はホストに何もないときだけ使う。DESIGN.md の「名前解決」）。今は `*.bacon.local` を引けない。メッセージの組み立てには `golang.org/x/net/dns/dnsmessage` を使っている。ホストの側の DNS サーバーにも同じものを使える。
- ポートの公開（`-p 80:80`）は、アドレスの指定がなければ `127.0.0.1` で待ち受ける（`internal/api/daemon.go`）。kiri が動いている機械では、`127.0.0.1:80` が kiri とぶつかる。
- `hostos.OpenURL` は `ShellExecute` を呼んでいる。同じ API に `runas` を渡せば、UAC の確認を出して補助の手順を起動できる。

### 2.6 実装して分かったこと（2026-12-16）

機械は 2.5 と同じ（Windows 11 Home Insider Preview 10.0.29716、ARM64、kiri と Tailscale あり）。設定画面の API から、名前と HTTPS の有効化と無効化を通しで試した。

- **NRPT から `127.0.0.2` に届いた**。UAC で `bacon install names` を管理者として動かすと、`.bacon.local → 127.0.0.2` の規則が入り、`Resolve-DnsName web47.bacon.local` が `127.0.0.2` を返した。curl.exe、Git for Windows の curl、Go、PowerShell の `Invoke-WebRequest`、Chrome と Edge（ヘッドレス）で `http://web47.bacon.local/` がコンテナに届いた。`http://bacon.local/` も引けて、名前の一覧が出た。kiri（`127.0.0.1:80`、`.kiri.local`）はそのまま動いていた。
- UAC の確認はタスクバーで待つことがある。設定画面は、確認の答えが来るまで「Waiting for your answer」を出す。
- **HTTPS**: CA はユーザーのストア（`Cert:\CurrentUser\Root`）に入れる。管理者は要らないが、Windows が「セキュリティ警告」で入れるかを聞き、外すときも聞く。入れたあと Go、PowerShell、Chrome、Edge は、そのままつながった。
- **curl.exe（Schannel）は CRL がないと止まる**。CA をストアに入れても、名前の証明書に失効を調べる先がないと `CRYPT_E_NO_REVOCATION_CHECK (0x80092012)` で失敗した（6.3、6.5 の問いの答え）。Git for Windows の curl も Schannel なので同じだった。そこで、Windows では名前の証明書に CRL の配布点 `http://bacon.local/ca.crl` を書き、ルーターがそこで CA の署名した空の CRL（7 日有効）を返すようにした。これで、どちらの curl も `--ssl-no-revoke` なしでつながった。CRL を取りに行く Windows の CryptNet も NRPT を通るので、`bacon.local` を引ける。macOS では `bacon.local` を引けず、CRL を見るクライアントもないので書かない。
- 無効にすると、NRPT の規則、`127.0.0.2` の待ち受け（UDP 53、TCP 80 と 443）、ストアの CA、`names` の CA のファイルが残らないことを確かめた。
- Node（`--use-system-ca`）と Firefox は試していない。

## 3. 調査結果: macOS（macOS 27.2.1、Apple Silicon）

### 3.1 方法

`/etc/resolver/bacon.local` を置き、管理者ではない普通のプロセスとして `127.0.0.1:15353` で DNS サーバーを動かした。

```
nameserver 127.0.0.1
port 15353
```

- 管理者でないと `127.0.0.1:53` は開けなかった（bind: permission denied）。**Windows との違い**。
- `/etc/resolver` のファイルにはポートを書けるので、53 番でなくても困らない。
- `scutil --dns` には `domain: bacon.local` の規則が mDNS 用の `local` とは別に載った。`.local` に一致する規則がこれと mDNS 用の 2 つあるとき、より長く一致する `bacon.local` の方が使われた。

### 3.2 結果

| 引き方 | `foo.bacon.local` | 規則なしの `foo.other.local` |
|---|---|---|
| 規則を置く前 | 5 秒待って「無い」（mDNS で探した） | — |
| dscacheutil | 127.0.0.1（すぐ返る） | — |
| curl | HTTP サーバーまで届いた（名前を引くのに 4 ms） | — |
| Go の普通のビルド | 127.0.0.1（5 ms） | 5 秒待って「無い」（mDNS で探した） |
| Go を `CGO_ENABLED=0` でビルド | 127.0.0.1（システムの resolver を使う） | — |
| Go を `GODEBUG=netdns=go` で実行 | **失敗**（`/etc/resolv.conf` の DNS に問い合わせた） | — |
| Safari | ページが開いた。HTTP に `Host: safari-probe.bacon.local` が届いた | — |
| 本物の mDNS 名（`<この Mac の名前>.local`） | — | 今までどおり引けた |

- DNS サーバーの記録から、問い合わせが 15353 番に届いていたことを確かめた。mDNS で待たされることもなかった。
- Safari は AAAA を先に問い合わせる。AAAA には「エラーではないが答えなし」（NOERROR で答えが 0 件）を返せば、IPv4 に移って問題なく開ける。
- mDNSResponder は `_dns.resolver.arpa`（SVCB、DDR の問い合わせ）も送ってくる。NXDOMAIN を返して問題なかった。

### 3.3 macOS で残っている確認

- Chrome（この機械に入っていないので試せなかった）
- bacon の DNS サーバーが止まっているときの挙動（待たされるのか、すぐ失敗するのか）
- 再起動したあとも規則が残るか（ファイルなので残るはず）

### 3.4 実装して分かったこと（2026-12-16）

- **管理者でないプロセスは、1024 番より下のポートを `0.0.0.0` でしか開けない**。`127.0.0.1:80` と `127.0.0.1:443` は permission denied、`127.0.0.2` は `lo0` に付いていないので開けない。そのため、ルーターは `0.0.0.0:80` と `0.0.0.0:443` で待ち受け、ループバックから来た接続だけを受ける（LAN 側のアドレスに送った接続は切られることを確かめた）。答えるアドレスは `127.0.0.1`。
- kiri も `*:80` と `*:443` を使うので、kiri と同時には動かせない。ポートが使われているときは、`lsof` で調べたプロセスの名前と PID をエラーに出す（Windows は `netstat -ano` と `QueryFullProcessImageName`）。`lsof` は自分のプロセスしか見えないので、管理者のプロセスは名前が出ない。
- DNS サーバーのポートは 15353 に固定した（5.3）。`/etc/resolver/bacon.local` に書くので、変えると管理者の操作がまた要る。
- **`bacon.local` そのものは引けない**。macOS は `.local` の下の 2 ラベルの名前を mDNS にしか問い合わせない（`/etc/resolver` があっても 5 秒待って失敗した）。`web.bacon.local` のような 3 ラベル以上は引ける。設定画面の説明では、名前の一覧（`http://bacon.local/`）を案内しない。
- **管理者の操作**: `osascript` の `do shell script … with administrator privileges` で `bacon install names` を root で動かす（引数は AppleScript の `quoted form of` で渡す）。キャンセルは `-128` で分かる。ダイアログは**パスワードだけで、Touch ID は出ない**。Authorization Services（`AuthorizationCopyRights` と `AuthorizationExecuteWithPrivileges`）を直接呼んでも、.app に包んでも、osascript を責任元のプロセスから切り離しても（`responsibility_spawnattrs_setdisclaim`）、同じだった。authd が Touch ID の PAM サービス（`authorization_la`）を選ばせるのは entitlement を持つクライアントだけである。Apple のフォーラムにも、サードパーティには方法がないとある。Touch ID を使えるのは、利用者が `/etc/pam.d/sudo_local` で `pam_tid.so` を有効にしたときの `sudo` くらいで、今回は使わないことにした。
- 登録したあと `dscacheutil -flushcache` と `killall -HUP mDNSResponder` で、名前が無かったという記憶を消す。`scutil --dns` に `domain: bacon.local`、`port: 15353` が載り、`dscacheutil`、curl、Go で引けた。
- **HTTPS**: CA は `security add-trusted-cert -r trustRoot -p ssl -k <ログインキーチェーン>` で、利用者の信頼設定に SSL 用として入れる。管理者は要らないが、macOS がパスワードか Touch ID を求める。外すときは `security remove-trusted-cert` のあと `delete-certificate -Z <SHA-1>`。信頼しているかは、`security trust-settings-export` の結果に CA の SHA-1 があるかで見る（確認のダイアログは出ない）。macOS の curl、Go（`crypto/x509` は OS の検証を使う）は、そのままつながった。Node は `NODE_EXTRA_CA_CERTS` に CA のファイルを渡してつながった。
- 無効にすると、`/etc/resolver/bacon.local`、CA のファイル、キーチェーンの証明書と信頼設定、待ち受けが残らないことを確かめた。
- `bacon install names` は root で動くので、`BACON_HOME` を開かないようにした（利用者のホームに root のファイルを作らないため）。

## 4. 調査結果: Linux（Ubuntu 26.10 ほか）

### 4.1 方法

設定を変えるには管理者権限が要る。開発機では sudo を使えなかったので、開発機では今の挙動を見るだけにして、設定を変える試験は QEMU/KVM の VM の中で行った。VM は配布元のクラウド用イメージから作った。

| 環境 | systemd | 名前解決の構成 |
|---|---|---|
| 開発機: Ubuntu 26.10 デスクトップ | 261 | systemd-resolved、NetworkManager、avahi、nss-mdns、Tailscale。何も変えていない |
| VM: Ubuntu 26.10 | 261 | systemd-resolved。avahi-daemon と libnss-mdns を足して、開発機と同じ `hosts: files mdns4_minimal [NOTFOUND=return] dns` にした |
| VM: Ubuntu 24.04 | 255 | 同上（avahi-daemon と libnss-mdns を足した） |
| VM: Debian 13 | 257 | systemd-resolved と nss-resolve（`hosts: files myhostname resolve [!UNAVAIL=return] dns`）。nss-mdns はない |

DNS サーバーは、管理者ではない普通のプロセスとして `127.0.0.1:15353` で動かした。

### 4.2 何も登録していないとき

開発機と Ubuntu の VM で同じ結果になった。

| 名前 | 結果 |
|---|---|
| `foo.bacon.local`（3 ラベル） | すぐに「無い」（8 ms） |
| `bacon.local`、`nosuch-xyz.local`（2 ラベル） | 5 秒待って「無い」（mDNS で探した） |
| `<この機械の名前>.local` | すぐ引けた（mDNS） |

- **nss-mdns は 3 ラベル以上の `.local` を扱わなかった**。`strace` で見ると、`foo.bacon.local` では avahi に接続せず、そのまま `127.0.0.53`（systemd-resolved）に問い合わせていた。心配していた `[NOTFOUND=return]` は、`*.bacon.local` の邪魔をしない。
- 2 ラベルの `.local` は nss-mdns が mDNS で探し、見つからないと `[NOTFOUND=return]` で止まる。DNS までは回らない。
- systemd-resolved は、登録のない `.local` を DNS サーバーに送らない（`resolvectl query` は「No appropriate name servers or networks for name found」）。Ubuntu は systemd-resolved の mDNS を切ってある（`/usr/lib/systemd/resolved.conf.d/00-disable-mdns.conf`）。

### 4.3 dns-delegate（systemd 258 以降）

systemd 258 から、特定のドメインを特定の DNS サーバーに任せる設定ファイル（`systemd.dns-delegate(5)`）が使える。ポートも書ける。

```
# /etc/systemd/dns-delegate.d/bacon.dns-delegate
[Delegate]
DNS=127.0.0.1:15353
Domains=~bacon.local
```

置いたあと `systemctl reload systemd-resolved` で効いた。`resolvectl status` には、リンクとは別の `Delegate bacon` として載った（`Default Route: no`）。

Ubuntu 26.10 の VM での結果:

| 引き方 | `foo.bacon.local` | ほかの名前 |
|---|---|---|
| getent（glibc の `gethostbyname`、`getaddrinfo`） | 127.0.0.1（5 ms） | — |
| `a.b.bacon.local`（4 ラベル） | 127.0.0.1 | — |
| `resolvectl query`、`dig @127.0.0.53` | 127.0.0.1 | — |
| curl | HTTP サーバーまで届いた（名前を引くのに 1 ms） | — |
| Go の普通のビルド、`CGO_ENABLED=0`、`GODEBUG=netdns=go`、`netdns=cgo` | どれも 127.0.0.1 | — |
| Chrome 159（ヘッドレス） | ページが開いた。HTTP に `Host: chrome-probe.bacon.local` が届いた | 規則のない `.local` は開けない |
| Firefox 162（snap、ヘッドレス） | HTTP に `Host: firefox-probe.bacon.local` が届いた | — |
| `bacon.local` そのもの（2 ラベル） | **引けない**（5 秒待って「無い」） | — |
| 規則のない `foo.other.local` | — | すぐに「無い」 |
| 本物の mDNS 名 | — | 今までどおり引けた |
| `example.com` など | — | 今までどおり引けた |

- DNS サーバーの記録に残ったのは `bacon.local` の下の問い合わせだけだった。ほかの名前は bacon のサーバーに来ない。
- **純 Go の resolver でも引けた**。`/etc/resolv.conf` が `127.0.0.53` を指していて、そこで systemd-resolved が振り分けるからである。**macOS との違い**。`dig` も `@127.0.0.53` なら引ける。
- **`bacon.local` そのものは glibc からは引けない**。2 ラベルなので nss-mdns が先に取り、mDNS で 5 秒探して止まる（4.2）。curl も Go の普通のビルドも同じだった。nss-mdns のない Debian 13 では引けた（4.4 の (a) で試した）。画面やリンクには `<name>.bacon.local` の形だけを使う。
- **DNS サーバーが止まっているとき**は、待たされずにすぐ失敗した（6 ms。`resolvectl query` は「Connection refused」）。ほかの名前には影響しなかった。サーバーを動かし直すと、すぐ引けるようになった。
- **再起動のあと**も規則は残っていた。
- **消すとき**は、ファイルを消して `systemctl reload systemd-resolved` をすれば、規則はすぐ消えた。
- systemd 257（Debian 13）と 255（Ubuntu 24.04）は、このファイルを置いても読まなかった。

### 4.4 systemd 257 以前

dns-delegate がないので、ほかの方法が要る。2 つ試した。

**(a) 全体の設定に書く**

```
# /etc/systemd/resolved.conf.d/bacon.conf
[Resolve]
DNS=127.0.0.1:15353
Domains=~bacon.local
```

- systemd 255、257、261 のどれでも `*.bacon.local` が引けた。
- ただし、**ほかの名前の問い合わせも bacon の DNS サーバーに届く**。全体の DNS サーバーは、どの経路ドメインにも合わない問い合わせの送り先にもなるからである。リンクが DNS サーバーを持っている普通の構成では、リンクの答えが使われるので、外の名前は今までどおり引けた（サーバーが止まっていても同じ）。
- **利用者が全体の `DNS=` をすでに設定していると壊れる**。Ubuntu 24.04 で、全体に `DNS=10.0.2.3` があり、リンクには DNS サーバーがない構成にして試した。`*.bacon.local` を 1 回引くと `Current DNS Server` が bacon のサーバーに切り替わり、そのあとは外の名前（`freedesktop.org` など）が引けなくなった。bacon のサーバーが NXDOMAIN を返し、それが正しい答えとして扱われるからである。
- 設定を読み直す方法が版で違う。255 には `systemctl reload systemd-resolved` がなく（「Job type reload is not applicable」）、`restart` が要る。
- **消すときは `restart` が要る**。257 と 261 では、ファイルを消して `reload` しただけだと、全体の `DNS Domain: ~bacon.local` が残った。`restart` で消えた。

**(b) ダミーのリンクに付ける**（Ubuntu 24.04 で試した）

```
ip link add bacon0 type dummy && ip link set bacon0 up
ip addr add 169.254.53.53/32 dev bacon0
resolvectl dns bacon0 127.0.0.1:15353
resolvectl domain bacon0 '~bacon.local'
resolvectl default-route bacon0 no
```

- `*.bacon.local` が引け、ほかの名前の問い合わせは bacon のサーバーに来なかった。全体の設定には触らないので、(a) の問題は起きない。
- リンクにアドレスがないと効かなかった（`Current Scopes: none`）。リンクローカルのアドレスを 1 つ付けると効いた。
- 上のコマンドは再起動で消える。残すにはリンクと設定を作り直す仕組みが要り、その作り方はネットワークを管理しているもの（NetworkManager か systemd-networkd か）で変わる。ここは試していない。

### 4.5 systemd-resolved のない構成

Debian 13 の VM で systemd-resolved を止め、`/etc/resolv.conf` に上流の DNS サーバーを直接書いた。

- `foo.bacon.local` は引けない。glibc は `/etc/resolv.conf` の DNS サーバーに送るだけで、ドメインごとに送り先を変える場所がない。
- NetworkManager の dnsmasq（`/etc/NetworkManager/dnsmasq.d/` に `server=/bacon.local/127.0.0.1#<port>`）は、`dns=dnsmasq` にしている機械でしか効かない。試していない。
- `/etc/hosts` はワイルドカードが使えない。Docker エイリアスを足すたびに管理者権限が要るので、要件に合わない。

### 4.6 ポート

- 管理者でないプロセスは 1024 番より下を開けない（`net.ipv4.ip_unprivileged_port_start = 1024`）。`127.0.0.1:53` も `127.0.0.2:53` も開けなかった。**Windows との違い**。macOS と同じく、DNS は 53 番以外で待ち受ける。
- **80 番と 443 番も同じ理由で開けない**（開発機でも「Permission denied」）。Windows のように `127.0.0.2` にしても変わらない（`127.0.0.2:8080` は開けたが、`127.0.0.2:80` と `127.0.0.2:443` は開けなかった）。`http://foo.bacon.local/` をポートなしで開けるようにするには、DNS とは別に次のどれかが要る。
  - `net.ipv4.ip_unprivileged_port_start=80` にする（管理者権限が要る）。VM で、管理者でないプロセスが 80 番と 443 番を開けるようになった。機械のすべてのプロセスに効く。
  - bacon の実行ファイルに `setcap cap_net_bind_service=+ep` を付ける（管理者権限が要る）。ファイルを置き換えると消える（コピーには付いてこなかった）ので、更新のたびに付け直すことになる。
  - ポートを付けた URL（`http://foo.bacon.local:8080/`）で済ませる。管理者権限は要らない。

### 4.7 Linux で残っている確認

- **実機での確認**。開発機（デスクトップ、NetworkManager、Tailscale）では、sudo が要るので登録を試していない。VM は開発機に合わせて作ったが、NetworkManager と Tailscale は VM にない。通る見込みだが、確かめる。

  ```sh
  sudo mkdir -p /etc/systemd/dns-delegate.d
  printf '[Delegate]\nDNS=127.0.0.1:15353\nDomains=~bacon.local\n' | sudo tee /etc/systemd/dns-delegate.d/bacon.dns-delegate
  sudo systemctl reload systemd-resolved
  go run tools/dnsprobe/dns.go &
  getent hosts foo.bacon.local
  # 後片付け
  sudo rm /etc/systemd/dns-delegate.d/bacon.dns-delegate && sudo systemctl reload systemd-resolved
  ```

- 設定画面から `pkexec` で登録する流れ（認証のダイアログが出るか、SSH 越しのときにどうなるか）。
- 画面のあるブラウザ。Chrome と Firefox はヘッドレスでしか試していない。Firefox の DNS over HTTPS を有効にしているときも試していない。
- 80 番と 443 番をどうするか（4.6）。
- systemd 257 以前で (a) と (b) のどちらにするか。(b) を選ぶなら、再起動のあとも残す方法。
- nss-mdns の設定を変えている機械（`/etc/mdns.allow` があるなど）と、Fedora や Arch など、ほかのディストリビューション。
- systemd-resolved のない構成を対象にするか。

### 4.8 実装して分かったこと（2026-12-19）

- `internal/localnames/resolver_linux.go` が 4.3 の dns-delegate に登録する。systemd 257 以前と、systemd-resolved に問い合わせない構成（`/etc/resolv.conf` に `127.0.0.53` がなく、nss-resolve もない。WSL の既定もこれ）は対象外とし、理由を表示して断る。
- 80 番と 443 番は、開ければ使い、`EACCES` なら 18080 番と 18443 番にして、画面の URL にポートを付ける。機械全体に効く sysctl は、bacon からは変えずに画面で案内する。
- 管理者権限は `pkexec` で得る。CA はシステムのストアに同じ方法で入れ、`certutil` があれば Chrome と Firefox の NSS データベースにも入れる。
- 確かめたこと: Ubuntu 26.04（systemd 259、ARM64、WSL2）で、専用の名前空間の中に systemd-resolved を動かし、glibc（getent）と Go から `*.bacon.local` が引けて、ルーターまで届いた（`internal/localnames/testdata/resolved.sh`）。ほかの `.local` の名前は引けないままだった。ネットワークが 1 つもないと、systemd-resolved は dns-delegate のサーバーにも問い合わせなかった。
- 確かめていないこと: `pkexec` のダイアログ、設定画面からの有効化と無効化、CA の登録、ブラウザ。

## 5. 設計への反映

### 5.1 待ち受けるアドレスを OS ごとに変える

| OS | 登録先 | DNS サーバーの待ち受け | A の答え、ルーターの待ち受け | 管理者権限 |
|---|---|---|---|---|
| Windows | NRPT `.bacon.local → 127.0.0.2` | `127.0.0.2:53` | `127.0.0.2`、`127.0.0.2:80` と `127.0.0.2:443` | 規則の登録と削除だけ |
| macOS | `/etc/resolver/bacon.local`（`nameserver 127.0.0.1`、`port <53 以外>`） | `127.0.0.1:<53 以外>` | `127.0.0.1` | ファイルの作成と削除だけ |
| Linux（systemd 258 以降） | `/etc/systemd/dns-delegate.d/bacon.dns-delegate`（`DNS=127.0.0.1:<53 以外>`、`Domains=~bacon.local`）。置いたあとと消したあとに `systemctl reload systemd-resolved` | `127.0.0.1:<53 以外>` | `127.0.0.1`。ルーターのポートは未定（4.6） | ファイルの作成と削除、reload だけ |
| Linux（systemd 257 以前） | 未定（4.4 の (a) か (b)） | `127.0.0.1:<53 以外>` | 同上 | 同上の見込み |
| Linux（systemd-resolved なし） | 対象にするか未定（4.5） | — | — | — |

- Windows で A の答えとルーターを `127.0.0.2` にするのは、kiri が `127.0.0.1` の 80 番と 443 番を使っているからである（2.3）。
- macOS で kiri と 80 番がぶつかるかは確かめていない。macOS の `lo0` には普通 `127.0.0.1` しか付いていないので、Windows と同じ方法は使えない見込みである（これも確かめていない）。
- Linux では、登録の前に systemd-resolved が動いているか（`/etc/resolv.conf` が `127.0.0.53` を指しているか）と systemd の版を調べ、どの方法を使うかを決める。対象外の構成では、DNS をエラーの状態にしてそう表示する。
- Linux は 80 番と 443 番を管理者なしで開けない。`127.0.0.2` にしても同じである（4.6）。
- Windows のポートの公開（`-p 80:80`）も、今は `127.0.0.1` で待ち受けるので kiri とぶつかる（2.5）。ルーターを通す名前と、ポートの公開をどう使い分けるかは、Docker エイリアスの機能で決める。

### 5.2 DNS サーバーが返す答え

- `bacon.local` と `*.bacon.local` の A には、ルーターが待ち受けているアドレスを返す（Windows は `127.0.0.2`、macOS は `127.0.0.1`）。
- AAAA には NOERROR で答えなしを返す（`::1` も返すなら、ルーターが IPv6 でも待ち受ける必要がある）。
- それ以外の名前には NXDOMAIN を返す。
- `bacon.local` そのものは、nss-mdns のある Linux では引けない（4.3）。答えは返すが、画面やリンクには使わない。

### 5.3 53 番以外のポートの決め方（macOS と Linux）

ポートは OS の設定ファイルに書くので、あとから変えると管理者権限がまた要る。「管理者権限は最初の 1 回だけ」にするには、ポートを固定して設定画面で変えられるようにし、そのポートを他のアプリが使っていたら DNS をエラーの状態にしてそう表示するのが単純である。調査のときは決めていなかった。macOS の実装では 15353 に固定した（`localnames.DNSPort`、3.4）。

### 5.4 気をつける点

- **純 Go の resolver は `/etc/resolver` を読まない**。`netgo` タグでビルドしたものや `GODEBUG=netdns=go` で動かしたものは失敗する。bacon 自身や、bacon が呼ぶ Go 製のツールは netgo でビルドしない。これは macOS だけの話で、Linux では純 Go の resolver でも引けた（4.3）。
- macOS の `dig` と `nslookup` も `/etc/resolver` を読まない。確かめるときやサポートの手順では `dscacheutil -q host -a name <name>` を使う。
- Windows の `nslookup` は NRPT を見ない（2.5）。確かめるときやサポートの手順では `Resolve-DnsName <name>` を使う。
- Docker のコンテナの中からは、ホストの `/etc/resolver` も NRPT も systemd-resolved の規則も効かない。コンテナの中から `.bacon.local` を引く必要があるかは、Docker エイリアスの機能の要件として別に決める。引かせるなら、コンテナの中の DNS サーバー（`127.0.0.11`）が自分で答えればよい（2.5）。
- Windows では、グループポリシーの NRPT がある機械でローカルの規則が効かない（2.5）。設定画面は、規則を登録したあとに `.bacon.local` の名前を実際に引いて、効いているかを確かめる。
- 設定画面で DNS を無効にしたときは、DNS サーバーを止めるだけでなく、OS の規則も消す。規則だけが残ると、`.bacon.local` を引くたびに答えのないサーバーに問い合わせることになる。Linux では、規則が残っていてもすぐ失敗するだけで、待たされはしなかった（4.3）。

## 6. HTTPS 証明書（Windows で一部、Linux は VM で試した）

6.1 から 6.3 は机上で整理したものである。Windows で確かめた分を 6.4 に、Linux で確かめた分を 6.6 に書き、6.1 から 6.3 にはその結果を足した。CA を信頼ストアに入れる操作は、Linux の VM でだけ試した。macOS では何も試していない。

### 6.1 方式

- bacon がローカル CA を 1 つ作り、OS の信頼ストアに入れる。サーバー証明書はその CA で出す（mkcert と同じ形）。
- サーバー証明書は、ルーターが TLS の SNI を見て、その名前の証明書をその場で出す。ワイルドカードの `*.bacon.local` は 1 段の名前にしか効かず、`a.b.bacon.local` にも `bacon.local` そのものにも効かないので、1 枚のワイルドカード証明書では足りない。Windows と Linux で、`*.bacon.local` の証明書が `a.b.bacon.local` に使えないことと、名前ごとに出せば通ることを確かめた（6.4、6.6）。kiri も名前ごとに出している。
- 管理者権限が要るのは、CA を信頼ストアに入れるときと外すときだけにする。サーバー証明書は bacon の中で出すので要らない。Linux では、ブラウザの分は管理者権限なしで入れられた（6.6）。

### 6.2 OS ごとの信頼ストア

| OS | 入れる先 | 管理者権限 | 確かめること |
|---|---|---|---|
| Windows | 現在のユーザーの「信頼されたルート証明機関」（`Cert:\CurrentUser\Root`） | 要らない。ただし入れるときに Windows が確認のダイアログを出す | Chrome と Edge がこれを使うか。コンピューターの方（`LocalMachine\Root`）に入れるなら管理者権限が要る |
| macOS | システムのキーチェーン（`security add-trusted-cert -d -r trustRoot -k /Library/Keychains/System.keychain`）。実装では、ログインキーチェーンの利用者の信頼設定にした（3.4） | 要る（ログインキーチェーンなら要らないが、macOS がパスワードか Touch ID を求める） | ログインキーチェーンに入れるだけで足りるか。足りても、信頼の設定を変えるときに認証のダイアログが出るか |
| Linux: コマンドとライブラリ | `/usr/local/share/ca-certificates` と `update-ca-certificates`（Debian 系。Ubuntu 26.10 で確かめた）、`/etc/pki/ca-trust/source/anchors` と `update-ca-trust`（Fedora 系。試していない） | 要る | Fedora 系 |
| Linux: Chrome | 利用者の NSS データベース（`~/.pki/nssdb`）。確かめた（6.6） | 要らない。ただし `certutil` が要る | snap や Flatpak の Chromium |
| Linux: Firefox | プロファイルのデータベース。確かめた（6.6） | 要らない。ただし `certutil` が要る | プロファイルが複数あるとき |

- **Linux のブラウザはシステムのストアを見ない**。システムのストアに入れただけでは、Chrome も Firefox も拒んだままだった（6.6）。Linux では 3 か所に入れる。
- Firefox は OS とは別に自分の信頼ストアを持っている。Windows と macOS で OS の信頼ストアを読む設定（`security.enterprise_roots.enabled`）が最初から有効になっているかを確かめる。
- curl、Go、Node.js、Python などが OS の信頼ストアを読むかは、ツールとビルドによって違う。読まないものには、CA の証明書ファイルの場所を出して、環境変数（`SSL_CERT_FILE`、`NODE_EXTRA_CA_CERTS` など）で渡してもらう。Windows の Node 26 は、何も指定しなければ OS の信頼ストアを読まなかった（6.4）。Ubuntu のパッケージの Node 24 は、何も指定しなくても読んだ（6.6）。

### 6.3 気をつける点

- **CA の秘密鍵**: 漏れると、その機械に対してどのサイトの証明書でも偽造できる。bacon の設定のディレクトリに、本人しか読めない権限で置く。無効にしたときは、信頼ストアから外すだけでなく秘密鍵も消す。
- **名前の制約**: CA 証明書に X.509 の Name Constraints を付け、`bacon.local` の下しか出せないようにすれば、鍵が漏れたときの被害を小さくできる。Windows では、curl.exe（Schannel）、Go、Node、Python が制約を守った（6.4）。Linux では、curl、wget、Go、OpenSSL、Python、Node に加えて、Chrome と Firefox も守った（6.6）。Windows のブラウザと macOS は確かめていない。守らない環境があるなら、効き目は「守る環境では」に限られる。DNS の名前の制約は IP アドレスには及ばないので、kiri と同じく IP アドレスをすべて除外する。
- **有効期間**: サーバー証明書は短くし（398 日以下）、期限が近づいたら bacon が出し直す。CA は長くしてよいが、作り直すと信頼ストアに登録し直すことになり、管理者権限がまた要る。
- **失効の確認**: Windows の curl.exe は証明書の失効を確認する。失効を調べる先（CRL、OCSP）のない試験用の証明書は、`--ssl-no-revoke` を付けないと通らなかった（6.4）。CA を信頼ストアに入れても止まったので、名前の証明書に CRL の配布点を書き、ルーターが空の CRL を返すことにした（2.6）。
- **443 番ポート**: ルーターが 443 番で待ち受けられるか。Windows は、管理者でなくても `127.0.0.2:443` を開けた。`127.0.0.1:443` は kiri が使っているので、80 番と同じく `127.0.0.2` で待ち受ける（5.1）。macOS は `127.0.0.1:53` を開けなかったので、`127.0.0.1:443` も開けない見込み。そのときに別のポート（URL にポートが付く）にするか、ほかの方法を探すかは、調査のときは決めていなかった。実装では `*:443` で待ち受け、ループバック以外からの接続を切る（3.4）。Linux は 1024 番より下に権限が要る。`127.0.0.2` にしても同じだった（4.6）。
- **外すとき**: 入れた場所ごとに外し方が違い、跡が残るものがある（Linux は 6.6）。入れた場所を設定に記録しておき、無効にするときにすべて外す。
- **コンテナの中**: ホストの信頼ストアはコンテナに効かない。コンテナ同士を HTTPS でつなぐ必要があるなら、CA の証明書をコンテナに入れる仕組みが別に要る。DNS と同じく、Docker エイリアスの機能の要件として決める。

### 6.4 調査結果: Windows

**kiri の仕組み（参考）**

- kiri は `127.0.0.1:443` でも待ち受けている。証明書は、接続してきた名前ごとにその場で発行する（SAN はその名前だけ、ECDSA、有効期間は約 13 か月、用途はサーバー認証）。
- 発行元は「Kiri Local Certificate Authority」である（ECDSA、20 年、パスの長さは 0）。**名前制約**が付いていて、署名できるのは `kiri.local` と `kiri.localhost` の下の名前だけである。IP アドレスはすべて除外している。
- この機械では、この CA は Windows の信頼ストアに入っていない（ユーザーのストアにも、マシンのストアにもない）。`curl.exe https://x.kiri.local/` は `SEC_E_UNTRUSTED_ROOT` で失敗する。

**試したこと**

[tools/dnsprobe/https.go](../tools/dnsprobe/https.go) を、管理者ではない普通のプロセスとして動かした。

- CA の鍵はメモリの中にだけ置く。CA の証明書には、kiri と同じ形の名前制約を付けた（許可するのは `bacon.local`、IP アドレスはすべて除外）。
- `127.0.0.2:443` では、接続してきた名前（SNI）ごとに証明書を発行する。クライアントが拒むかを見るために、制約の外の名前にも発行する。
- `127.0.0.2:8443` では、証明書 1 枚を使う。SAN には `*.bacon.local` と `bacon.local` の 2 つを書いた。

CA は信頼ストアに入れず、CA のファイルを各クライアントに直接渡した（理由は 6.5）。名前は `--resolve` などで `127.0.0.2` に向けた。

| 接続先 | curl.exe 8.22（Schannel、`--cacert`） | Go 1.27（`RootCAs`） | Node 26（`NODE_EXTRA_CA_CERTS`） | Python 3.15（`cafile`） |
|---|---|---|---|---|
| 名前ごと: `foo.bacon.local` | 200 | 200 | 200 | つながった |
| 名前ごと: `a.b.bacon.local` | 200 | 200 | 200 | つながった |
| 名前ごと: `foo.other.test`（制約の外） | 拒んだ（名前制約） | 拒んだ（名前制約） | 拒んだ（名前制約） | 拒んだ（名前制約） |
| ワイルドカード: `foo.bacon.local` | 200 | 200 | 200 | つながった |
| ワイルドカード: `bacon.local` | 200 | 200 | 200 | つながった |
| ワイルドカード: `a.b.bacon.local` | 拒んだ（名前が合わない） | 拒んだ（名前が合わない） | 拒んだ（名前が合わない） | 拒んだ（名前が合わない） |

curl.exe の列は `--ssl-no-revoke` を付けた結果である（下の「分かったこと」）。

**分かったこと**

- **名前制約は 4 つとも守った**。Windows の証明書の検証（curl.exe の Schannel。エラーは `0x4000`、許可されていない名前制約）、Go、OpenSSL（Node と Python）のどれも、`bacon.local` の外の名前の証明書を拒んだ。CA の鍵が漏れても、`bacon.local` の外のサイトにはなりすませない。
- **ワイルドカードは 1 段しか覆わない**。`*.bacon.local` の証明書は `a.b.bacon.local` に使えない。名前ごとに発行すれば、何段の名前でも通る。
- **curl.exe は失効の確認で止まる**。`--ssl-no-revoke` を付けないと、6 つとも「the revocation status is unknown」で失敗した。試験用の証明書には、失効を調べる先（CRL、OCSP）を書いていない。CA を信頼ストアに入れたときも同じになるかは、確かめていない（6.5）。
- **Node は Windows の信頼ストアを読まない**。CA を渡さないと `UNABLE_TO_VERIFY_LEAF_SIGNATURE` で失敗した。エラーの文面は `--use-system-ca` を案内している。
- 管理者でなくても `127.0.0.2:443` を開けた（2.5）。

### 6.5 Windows で残っている確認

（2.6 で、実装したものを使ってユーザーのストアへの登録と削除、Chrome と Edge、curl.exe を確かめた。以下は調査のときの記録。）

**CA を信頼ストアに入れる操作は、まだ試していない**。調査に使った Claude Code が、ルート証明書をストアに足す操作（`certutil -user -addstore Root`）を安全のために止めた。そのため、次のことが分かっていない。

- ユーザーのストア（`Cert:\CurrentUser\Root`）に入れるのに、6.2 の表のとおり管理者権限が要らないか。Windows が確認のダイアログを出すか。消すときはどうか。
- マシンのストア（`Cert:\LocalMachine\Root`）に入れる場合との違い（こちらは管理者権限が要るはず）。
- ストアに入れた CA を、Chrome と Edge が信頼するか。名前制約を守るか。
- ~~ストアに入れた CA で、curl.exe が `--ssl-no-revoke` なしでつながるか。~~ つながらなかった。CRL を出すことで解決した（2.6）。
- Node の `--use-system-ca` で通るか。
- Firefox（この機械に入っていない）。

試すときの手順:

```powershell
go run tools/dnsprobe/https.go -wild 127.0.0.2:8443 -ca $env:TEMP\bacon-probe-ca.crt
certutil -user -addstore Root $env:TEMP\bacon-probe-ca.crt
curl.exe --resolve foo.bacon.local:443:127.0.0.2 https://foo.bacon.local/
curl.exe --resolve foo.other.test:443:127.0.0.2 https://foo.other.test/   # 拒まれるはず
# 後片付け
certutil -user -delstore Root "bacon probe CA (temporary)"
```

試験用の CA の鍵はプロセスのメモリにしかなく、プロセスを止めれば消える。CA の有効期間は 7 日にしてある。

### 6.6 調査結果: Linux

**試したこと**

Ubuntu 26.10 の VM（4.1 と同じ構成）で試した。開発機では試していない。

```sh
go run tools/dnsprobe/https.go -addr 127.0.0.1:18443 -wild 127.0.0.1:18444 -ca ca.crt
# 比べるための、名前制約のない CA
go run tools/dnsprobe/https.go -addr 127.0.0.1:18445 -constrain "" -ca ca-plain.crt
```

- 18443 番は名前ごとの発行、18444 番はワイルドカード（`*.bacon.local` と `bacon.local`）である。CA の証明書は Windows の試験（6.4）と同じ形で、名前制約が付いている。
- `*.bacon.local` の名前は dns-delegate（4.3）で引いた。`foo.other.test` と `bacon.local` は `/etc/hosts` に書いた。
- 6.4 と違い、CA は信頼ストアに入れた。クライアントには CA のファイルを渡していない。
- クライアントは、Ubuntu のパッケージで入れた curl 8.20、wget、OpenSSL 4.0、Python 3.14（`urllib` と `requests`）、Node 24 と、Go 1.27（[tools/dnsprobe/get.go](../tools/dnsprobe/get.go)）、Chrome 159、Firefox 162（snap）。ブラウザはヘッドレスで動かし、HTTPS サーバーの記録に要求が届いたかで判定した。

**CA の登録先ごとの結果**

何も登録していないときは、どのクライアントも拒んだ。そこから登録先を 1 つずつ足した。

| 登録先 | 管理者権限 | 通るようになったもの | 通らないもの |
|---|---|---|---|
| システムのストア（`/usr/local/share/ca-certificates/` に置いて `update-ca-certificates`） | 要る | curl、wget、Go、OpenSSL、Python、Node | **Chrome、Firefox** |
| 利用者の NSS データベース（`certutil -d sql:$HOME/.pki/nssdb -A -t "C,,"`） | **要らない** | Chrome | Firefox |
| Chrome のポリシー（`/etc/opt/chrome/policies/managed/` の JSON の `CACertificates`） | 要る | Chrome | — |
| Firefox のプロファイル（プロファイルのディレクトリに同じ `certutil`） | **要らない** | Firefox | — |
| Firefox のポリシー（`/etc/firefox/policies/policies.json` の `Certificates.Install`） | 要る | Firefox（下の注意あり） | — |

**証明書の形ごとの結果**

「コマンド」は curl、wget、Go、OpenSSL、Python、Node で、6 つとも同じ結果だった。CA は、コマンドにはシステムのストア、Chrome には NSS データベース、Firefox にはプロファイルで渡した。

| 接続先 | コマンド | Chrome | Firefox |
|---|---|---|---|
| 名前ごと: `foo.bacon.local` | 通った | 通った | 通った |
| 名前ごと: `a.b.bacon.local` | 通った | 通った | 通った |
| 名前ごと: `foo.other.test`（制約の外） | 拒んだ（名前制約） | 拒んだ | 拒んだ |
| ワイルドカード: `foo.bacon.local` | 通った | 通った | — |
| ワイルドカード: `bacon.local` | 通った | — | — |
| ワイルドカード: `a.b.bacon.local` | 拒んだ（名前が合わない） | 拒んだ | 拒んだ |
| 名前制約のない CA の `foo.other.test`（比べるため） | — | 通った | 通った |

**分かったこと**

- **ブラウザはシステムのストアを見ない**。ブラウザには別に登録する。
- **ブラウザの分は管理者権限なしで登録できる**。1.2 の表では「信頼ストアに入れるときと外すときに要る」としたが、Linux で管理者権限が要るのは、コマンドとライブラリの分だけである。
- **名前制約は、ブラウザも含めてどれも守った**。Chrome と Firefox が `foo.other.test` を拒んだのが制約のためであることは、制約のない CA では通ることで確かめた。
- **ワイルドカードは 1 段しか覆わない**。Windows（6.4）と同じである。
- **`certutil` は標準では入っていない**（`libnss3-tools` のパッケージ。開発機にもなかった）。管理者権限なしの方法を使うには、これを入れてもらうか、bacon が NSS のデータベースを自分で書く必要がある。
- `~/.pki/nssdb` は、開発機にも VM にもなかった。`certutil -N --empty-password` で作ってから入れたら、Chrome が読んだ。
- Firefox が snap のとき、プロファイルは `~/snap/firefox/common/.mozilla/firefox/<profile>/` にある。
- **Firefox のポリシーの注意**:
  - `ImportEnterpriseRoots` は効かなかった（システムのストアを読むようにはならない）。
  - `Certificates.Install` に `/usr/local/share/ca-certificates/` の下のパスを書いても読まなかった。`/etc/firefox/policies/` の下に置いたファイルは読んだ。
  - **ポリシーを消しても信頼が残った**。Firefox が CA をプロファイルのデータベースに書き込むからである。そのときの名前は Firefox が決める（`bacon probe CA (temporary) - bacon probe`。CN と O をつないだもの）。`certutil -L` で名前を調べて `certutil -D` で消すと、拒むようになった。
- **curl は失効の確認で止まらなかった**。Windows の curl.exe（6.4）と違い、何も付けずに通った。
- **Node はシステムのストアを読んだ**。Windows の Node 26（6.4）と違う。Python の `requests` も読んだ。どちらも Ubuntu のパッケージだからで、配布元の Node や pip で入れた certifi は自分のルート証明書を持っているので、同じにはならない見込み（試していない）。
- **外すとき**:
  - システムのストアは、ファイルを消して `update-ca-certificates` をすれば、コマンドは拒むようになった。ただし `/etc/ssl/certs/` に切れたリンクが 2 つ残った。`update-ca-certificates --fresh` で消えた。
  - NSS データベースとプロファイルは `certutil -D`、Chrome のポリシーは JSON を消すだけで、次の起動から拒むようになった。

### 6.7 Linux で残っている確認

- 開発機と、画面のあるブラウザ。VM のヘッドレスでしか試していない。Chrome のポリシーを置いたときに「組織によって管理されています」と出るかも見る。
- `certutil` がないときにどうするか（入れてもらうか、Chrome と Firefox のポリシーを管理者で置くか、NSS のデータベースを bacon が書くか）。
- snap や Flatpak の Chromium。NSS データベースの場所が違う見込み。
- Firefox のプロファイルが複数あるとき、あとからプロファイルが増えたとき。
- Fedora 系など、ほかのディストリビューション（6.2）。
- Java（独自の `cacerts`）、配布元の Node、pip の certifi。

## 7. 付録: 試験に使ったもの

[tools/dnsprobe](../tools/dnsprobe) に置いた。どれも `//go:build ignore` なので、`go run tools/dnsprobe/<file>.go` で 1 つずつ動かす。

- `dns.go`: 問い合わせを記録する最小の DNS サーバー（Go の標準ライブラリだけで書いた。`-addr` で待ち受けを変える。既定は `127.0.0.1:15353`。`-a` で A の答えを変える。既定は `127.0.0.1`）
- `lookup.go`: `net.DefaultResolver.LookupHost` で引いて、かかった時間を出すもの
- `http.go`: Host ヘッダを記録する HTTP サーバー（`-addr` で待ち受けを変える。既定は `127.0.0.1:18080`）
- `get.go`: Go の標準の HTTP クライアントで URL を開くもの。OS の信頼ストアに入れた CA を Go が信頼するかを見る
- `https.go`: 試験用の CA を作り、名前ごとの証明書（`-addr`、既定は `127.0.0.2:443`）とワイルドカードの証明書（`-wild`）で待ち受ける HTTPS サーバー。CA の証明書だけを `-ca` のファイルに書く。`-constrain` で名前制約を変える
