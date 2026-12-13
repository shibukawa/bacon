# `.local` の名前解決、HTTPS 証明書、設定画面

状態: 調査だけ。実装はまだない。調査日は 2026-12-14。

## OS ごとの状況

| OS | 方式 | 確かめたこと | 残っていること |
|---|---|---|---|
| Windows | NRPT `.tct.local → 127.0.0.2`、`127.0.0.2:53` で待ち受け。A の答えとルーターの待ち受けも `127.0.0.2` にする（2.3） | NRPT 方式そのもの（kiri で）。`127.0.0.2` の 53、80、443 番を管理者なしで開けること。kiri、Tailscale、ICS がいても開けること（2.5） | NRPT から `127.0.0.2` に届くか、サーバーが止まっているとき、グループポリシーのある機械（2.4） |
| macOS | `/etc/resolver/tct.local`、`127.0.0.1:<53 以外>` で待ち受け | OS の resolver、curl、Go、Safari | Chrome、サーバーが止まっているとき、再起動のあと（3.3）。ポートが使われていたとき（5.3） |
| Linux（KVM） | 未定。systemd-resolved の経路ドメインが第一候補 | まだ何も試していない | 4 の全部 |

HTTPS 証明書（6）:

| OS | 確かめたこと | 残っていること |
|---|---|---|
| Windows | 証明書の形（名前制約を付けた CA、名前ごとの発行、ワイルドカード）。CA のファイルを直接渡した curl.exe、Go、Node、Python で | 信頼ストアへの登録と削除、Chrome と Edge（6.5） |
| macOS | まだ何も試していない | 全部 |
| Linux | まだ何も試していない | 全部 |

## 1. 要件

### 1.1 `.tct.local` の名前で開発用のサービスを開けるようにする

- `*.tct.local` のどの名前にも、この機械のループバックのアドレスを 1 つ返す（Windows は `127.0.0.2`、macOS は `127.0.0.1`。理由は 2.3）。あとは HTTP ルーターが Host ヘッダで振り分ける。
- Windows と macOS の両方で、OS 標準の名前解決とブラウザから引けるようにする。
- 先に入っている kiri（`*.kiri.local`）と共存させる。
- 管理者権限が要るのは、最初の 1 回の登録だけにする。DNS サーバー本体は、管理者ではない普通のプロセスとして動かす。

### 1.2 設定画面

今の画面には通信モニターしかない。次の機能をそれぞれ有効・無効に切り替える設定画面を作る。

| 機能 | 有効・無効を切り替えたときにすること | 管理者権限 |
|---|---|---|
| 通信モニター | 今ある機能。表示・記録を止めるか動かすか | 要らない |
| Docker エイリアス | コンテナに名前（`<name>.tct.local` など）を作るか消すか | 要らない見込み（Docker の API を使う） |
| DNS（`.tct.local`） | OS に規則を登録するか消すか。内蔵の DNS サーバーを動かすか止めるか | 登録と削除のときだけ要る |
| HTTPS 証明書 | ローカル CA を作り、OS の信頼ストアに入れるか外すか。`*.tct.local` の証明書を出すか | 信頼ストアに入れるときと外すときに要る |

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
- 管理者でなくても `127.0.0.2:53` を開けた。そこに問い合わせると `foo.tct.local` に 127.0.0.1 が返った。
- そのため、tct は `.tct.local → 127.0.0.2` の規則にすれば共存できる見込み。
- **80 番と 443 番も kiri が使っている**。`127.0.0.1` と `::1` の 80 番と 443 番は、WSL の `wslrelay.exe` が待ち受けていて、kiri のルーターにつながっている。`*.tct.local` に `127.0.0.1` を返すと、`http://foo.tct.local/` は kiri のルーターに届く（`Host: foo.tct.local` を `127.0.0.1:80` に送ると、kiri から 404 が返った）。
- 管理者でなくても `127.0.0.2:80` と `127.0.0.2:443` を開けた。`curl.exe -H "Host: foo.tct.local" http://127.0.0.2/` は tct の試験用のサーバーに届き、kiri は今までどおり `127.0.0.1:80` で答えた。
- Chrome と Edge（ヘッドレス）も、`127.0.0.2:80` のページを開けた。ただし、名前はブラウザのオプション（`--host-resolver-rules`）で `127.0.0.2` に向けた。NRPT を通した確認は 2.4 に残っている。
- そのため Windows では、DNS サーバーの待ち受けだけでなく、**A の答えとルーターの待ち受けも `127.0.0.2` にする**（5.1、5.2）。

### 2.4 Windows で残っている確認

- NRPT から `127.0.0.2` に問い合わせが届くか。規則の追加に管理者権限が要る。規則を足し、試験のあとで消すスクリプトを管理者として起動したが、UAC の確認に答えがなかったので、まだ試せていない。

  ```powershell
  # 試験用のサーバー（管理者でなくてよい）
  go run tools/dnsprobe/dns.go -addr 127.0.0.2:53 -a 127.0.0.2
  go run tools/dnsprobe/http.go -addr 127.0.0.2:80
  # 管理者で
  Add-DnsClientNrptRule -Namespace '.tct.local' -NameServers '127.0.0.2' -Comment 'tct probe (temporary)'
  # 後片付け（管理者で）
  Get-DnsClientNrptRule | ? Comment -eq 'tct probe (temporary)' | Remove-DnsClientNrptRule -Force
  ```

- 規則を入れたうえで、2.2 と同じ表（Resolve-DnsName、getaddrinfo、curl.exe、Go、Chrome、Edge）を `.tct.local` で埋める。
- tct の DNS サーバーが止まっているときに、名前を引く側がどれだけ待たされるか。`127.0.0.2:53` に直接問い合わせたときは、すぐに失敗した（2.5）。NRPT を通したときも同じかは分からない。
- グループポリシーで NRPT の規則が配られている機械。そこではローカルの規則が無視される（2.5）。この機械では試せない。

### 2.5 追加の調査（管理者なしで確かめたこと）

機械は Windows 11 Home Insider Preview（10.0.29716、ARM64）。kiri、Tailscale、WSL が入っている。Chrome は 158、Edge は 160。

**NRPT の規則の置き場所**

- 規則の置き場所は 2 つある。ローカル（`HKLM\SYSTEM\CurrentControlSet\Services\Dnscache\Parameters\DnsPolicyConfig`）と、グループポリシー（`HKLM\SOFTWARE\Policies\Microsoft\Windows NT\DNSClient\DnsPolicyConfig`）である。
- この機械にはローカルのキーだけがある。そこに kiri の規則と Tailscale の規則（`.ts.net` と逆引き。`100.100.100.100` に向けている）が並んでいる。名前空間が違えば、他のアプリの規則と共存できる。
- Microsoft の資料（[Name Resolution Policy Table](https://learn.microsoft.com/en-us/windows-server/networking/dns/name-resolution-policy-table)）によると、ドメインのグループポリシーに NRPT の設定が 1 つでもあると、ローカルの設定はすべて無視される。Tailscale はその場合に、グループポリシーの側のキーにも規則を書いている（`net/dns/nrpt_windows.go`）。tct はローカルにだけ書き、グループポリシーの側のキーがあるときは「この機械では DNS を有効にできない」と表示するのが単純である。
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

**kiri の登録の手順（tct の補助の手順の手本になる）**

- `kiri-admin.ps1 -Dns -Suffix kiri.local [-Off]` は、同じ名前空間の規則を消し、`-Off` でなければ規則を足し、最後に `Clear-DnsClientCache` を呼ぶ。2 回実行しても規則は 1 つである。
- 管理者の PowerShell に渡すのは、スクリプトのファイルと引数である。スクリプトの本文を符号化して渡す形は、Defender に止められたとスクリプトの注釈に書いてある。
- `kiri-win.exe` は、実行する前にスクリプトの SHA-256 を、ビルドしたときの値と比べる。

**tct の今の実装**

- ホストの側の DNS サーバー、Host ヘッダで振り分けるルーター、設定画面、管理者として実行する補助の手順は、どれもまだない。
- コンテナの中の DNS サーバー（`internal/kernel/dns.go`、`127.0.0.11`）は、コンテナの名前に答え、それ以外を外の DNS サーバー（既定は `8.8.8.8` と `1.1.1.1`）に回す。今は `*.tct.local` を引けない。メッセージの組み立てには `golang.org/x/net/dns/dnsmessage` を使っている。ホストの側の DNS サーバーにも同じものを使える。
- ポートの公開（`-p 80:80`）は、アドレスの指定がなければ `127.0.0.1` で待ち受ける（`internal/api/daemon.go`）。kiri が動いている機械では、`127.0.0.1:80` が kiri とぶつかる。
- `hostos.OpenURL` は `ShellExecute` を呼んでいる。同じ API に `runas` を渡せば、UAC の確認を出して補助の手順を起動できる。

## 3. 調査結果: macOS（macOS 27.2.1、Apple Silicon）

### 3.1 方法

`/etc/resolver/tct.local` を置き、管理者ではない普通のプロセスとして `127.0.0.1:15353` で DNS サーバーを動かした。

```
nameserver 127.0.0.1
port 15353
```

- 管理者でないと `127.0.0.1:53` は開けなかった（bind: permission denied）。**Windows との違い**。
- `/etc/resolver` のファイルにはポートを書けるので、53 番でなくても困らない。
- `scutil --dns` には `domain: tct.local` の規則が mDNS 用の `local` とは別に載った。`.local` に一致する規則がこれと mDNS 用の 2 つあるとき、より長く一致する `tct.local` の方が使われた。

### 3.2 結果

| 引き方 | `foo.tct.local` | 規則なしの `foo.other.local` |
|---|---|---|
| 規則を置く前 | 5 秒待って「無い」（mDNS で探した） | — |
| dscacheutil | 127.0.0.1（すぐ返る） | — |
| curl | HTTP サーバーまで届いた（名前を引くのに 4 ms） | — |
| Go の普通のビルド | 127.0.0.1（5 ms） | 5 秒待って「無い」（mDNS で探した） |
| Go を `CGO_ENABLED=0` でビルド | 127.0.0.1（システムの resolver を使う） | — |
| Go を `GODEBUG=netdns=go` で実行 | **失敗**（`/etc/resolv.conf` の DNS に問い合わせた） | — |
| Safari | ページが開いた。HTTP に `Host: safari-probe.tct.local` が届いた | — |
| 本物の mDNS 名（`<この Mac の名前>.local`） | — | 今までどおり引けた |

- DNS サーバーの記録から、問い合わせが 15353 番に届いていたことを確かめた。mDNS で待たされることもなかった。
- Safari は AAAA を先に問い合わせる。AAAA には「エラーではないが答えなし」（NOERROR で答えが 0 件）を返せば、IPv4 に移って問題なく開ける。
- mDNSResponder は `_dns.resolver.arpa`（SVCB、DDR の問い合わせ）も送ってくる。NXDOMAIN を返して問題なかった。

### 3.3 macOS で残っている確認

- Chrome（この機械に入っていないので試せなかった）
- tct の DNS サーバーが止まっているときの挙動（待たされるのか、すぐ失敗するのか）
- 再起動したあとも規則が残るか（ファイルなので残るはず）

## 4. Linux（まだ試していない）

ここは机上で整理しただけで、どれも確かめていない。Linux はディストリビューションごとに名前解決の構成が違うので、試すときは少なくとも Ubuntu（systemd-resolved と nss-mdns が入っている）と、systemd-resolved のない構成の 2 つで確かめる。

### 4.1 候補

| 方式 | やること | 気になる点 |
|---|---|---|
| systemd-resolved（第一候補） | `/etc/systemd/resolved.conf.d/` に設定を置き、`~tct.local` を経路ドメインとして tct の DNS サーバーに向ける。`DNS=` にはポートを書ける（`127.0.0.1:<port>`） | 全体の設定に置いた DNS サーバーが、`tct.local` 以外の問い合わせにも使われないか。使われるなら、ダミーのリンクに付ける（`resolvectl dns` / `resolvectl domain`、`DNSDefaultRoute=no`）必要がある |
| NetworkManager の dnsmasq | `/etc/NetworkManager/dnsmasq.d/` に `server=/tct.local/127.0.0.1#<port>` を置く | `dns=dnsmasq` にしている機械でしか効かない |
| `/etc/hosts` | 名前を 1 つずつ書く | ワイルドカードが使えない。Docker エイリアスを足すたびに管理者権限が要るので、要件に合わない |

### 4.2 気をつける点

- **nss-mdns**: Ubuntu などの `/etc/nsswitch.conf` には `hosts: files mdns4_minimal [NOTFOUND=return] dns` と書いてある。この書き方だと、mDNS で見つからなかった `.local` の名前は DNS まで回らず、systemd-resolved の設定が効かない見込み。`nsswitch.conf` を書き換えるのは影響が大きいので、まずこの書き方で本当に止まるかを確かめる。
- **53 番ポート**: 管理者でないプロセスは、普通は 1024 番より下を開けない（`net.ipv4.ip_unprivileged_port_start` を変えていなければ）。`127.0.0.53:53` は systemd-resolved が使っている。macOS と同じく 53 番以外で待ち受ける。
- **ブラウザ**: Chrome は Linux で独自の DNS を使うことがある。その場合に systemd-resolved の経路ドメインに従うかを確かめる。
- **管理者の操作**: 設定画面からは `pkexec` で補助の手順を呼ぶ形になる見込み。

## 5. 設計への反映

### 5.1 待ち受けるアドレスを OS ごとに変える

| OS | 登録先 | DNS サーバーの待ち受け | A の答え、ルーターの待ち受け | 管理者権限 |
|---|---|---|---|---|
| Windows | NRPT `.tct.local → 127.0.0.2` | `127.0.0.2:53` | `127.0.0.2`、`127.0.0.2:80` と `127.0.0.2:443` | 規則の登録と削除だけ |
| macOS | `/etc/resolver/tct.local`（`nameserver 127.0.0.1`、`port <53 以外>`） | `127.0.0.1:<53 以外>` | `127.0.0.1` | ファイルの作成と削除だけ |
| Linux | 未定（4） | `127.0.0.1:<53 以外>` の見込み | 未定 | 設定ファイルの作成と削除だけの見込み |

- Windows で A の答えとルーターを `127.0.0.2` にするのは、kiri が `127.0.0.1` の 80 番と 443 番を使っているからである（2.3）。
- macOS で kiri と 80 番がぶつかるかは確かめていない。macOS の `lo0` には普通 `127.0.0.1` しか付いていないので、Windows と同じ方法は使えない見込みである（これも確かめていない）。
- Windows のポートの公開（`-p 80:80`）も、今は `127.0.0.1` で待ち受けるので kiri とぶつかる（2.5）。ルーターを通す名前と、ポートの公開をどう使い分けるかは、Docker エイリアスの機能で決める。

### 5.2 DNS サーバーが返す答え

- `tct.local` と `*.tct.local` の A には、ルーターが待ち受けているアドレスを返す（Windows は `127.0.0.2`、macOS は `127.0.0.1`）。
- AAAA には NOERROR で答えなしを返す（`::1` も返すなら、ルーターが IPv6 でも待ち受ける必要がある）。
- それ以外の名前には NXDOMAIN を返す。

### 5.3 53 番以外のポートの決め方（macOS と Linux）

ポートは OS の設定ファイルに書くので、あとから変えると管理者権限がまた要る。「管理者権限は最初の 1 回だけ」にするには、ポートを固定して設定画面で変えられるようにし、そのポートを他のアプリが使っていたら DNS をエラーの状態にしてそう表示するのが単純である。まだ決めていない。

### 5.4 気をつける点

- **純 Go の resolver は `/etc/resolver` を読まない**。`netgo` タグでビルドしたものや `GODEBUG=netdns=go` で動かしたものは失敗する。tct 自身や、tct が呼ぶ Go 製のツールは netgo でビルドしない。
- macOS の `dig` と `nslookup` も `/etc/resolver` を読まない。確かめるときやサポートの手順では `dscacheutil -q host -a name <name>` を使う。
- Windows の `nslookup` は NRPT を見ない（2.5）。確かめるときやサポートの手順では `Resolve-DnsName <name>` を使う。
- Docker のコンテナの中からは、ホストの `/etc/resolver` も NRPT も効かない。コンテナの中から `.tct.local` を引く必要があるかは、Docker エイリアスの機能の要件として別に決める。引かせるなら、コンテナの中の DNS サーバー（`127.0.0.11`）が自分で答えればよい（2.5）。
- Windows では、グループポリシーの NRPT がある機械でローカルの規則が効かない（2.5）。設定画面は、規則を登録したあとに `.tct.local` の名前を実際に引いて、効いているかを確かめる。
- 設定画面で DNS を無効にしたときは、DNS サーバーを止めるだけでなく、OS の規則も消す。規則だけが残ると、`.tct.local` を引くたびに答えのないサーバーに問い合わせることになる。

## 6. HTTPS 証明書（Windows で一部だけ試した）

6.1 から 6.3 は机上で整理したものである。Windows で確かめた分を 6.4 に書き、6.1 から 6.3 にはその結果を足した。CA を信頼ストアに入れる操作は、どの OS でもまだ試していない。macOS と Linux では何も試していない。

### 6.1 方式

- tct がローカル CA を 1 つ作り、OS の信頼ストアに入れる。サーバー証明書はその CA で出す（mkcert と同じ形）。
- サーバー証明書は、ルーターが TLS の SNI を見て、その名前の証明書をその場で出す。ワイルドカードの `*.tct.local` は 1 段の名前にしか効かず、`a.b.tct.local` にも `tct.local` そのものにも効かないので、1 枚のワイルドカード証明書では足りない。Windows で、`*.tct.local` の証明書が `a.b.tct.local` に使えないことと、名前ごとに出せば通ることを確かめた（6.4）。kiri も名前ごとに出している。
- 管理者権限が要るのは、CA を信頼ストアに入れるときと外すときだけにする。サーバー証明書は tct の中で出すので要らない。

### 6.2 OS ごとの信頼ストア

| OS | 入れる先 | 管理者権限 | 確かめること |
|---|---|---|---|
| Windows | 現在のユーザーの「信頼されたルート証明機関」（`Cert:\CurrentUser\Root`） | 要らない。ただし入れるときに Windows が確認のダイアログを出す | Chrome と Edge がこれを使うか。コンピューターの方（`LocalMachine\Root`）に入れるなら管理者権限が要る |
| macOS | システムのキーチェーン（`security add-trusted-cert -d -r trustRoot -k /Library/Keychains/System.keychain`） | 要る | ログインキーチェーンに入れるだけで足りるか。足りても、信頼の設定を変えるときに認証のダイアログが出るか |
| Linux | `/usr/local/share/ca-certificates` と `update-ca-certificates`（Debian 系）、`/etc/pki/ca-trust/source/anchors` と `update-ca-trust`（Fedora 系） | 要る | Chrome と Firefox は NSS のデータベース（`~/.pki/nssdb` など）を見るので、そちらにも入れる必要があるか（こちらは管理者権限が要らない） |

- Firefox は OS とは別に自分の信頼ストアを持っている。Windows と macOS で OS の信頼ストアを読む設定（`security.enterprise_roots.enabled`）が最初から有効になっているかを確かめる。
- curl、Go、Node.js、Python などが OS の信頼ストアを読むかは、ツールとビルドによって違う。読まないものには、CA の証明書ファイルの場所を出して、環境変数（`SSL_CERT_FILE`、`NODE_EXTRA_CA_CERTS` など）で渡してもらう。Windows の Node 26 は、何も指定しなければ OS の信頼ストアを読まなかった（6.4）。

### 6.3 気をつける点

- **CA の秘密鍵**: 漏れると、その機械に対してどのサイトの証明書でも偽造できる。tct の設定のディレクトリに、本人しか読めない権限で置く。無効にしたときは、信頼ストアから外すだけでなく秘密鍵も消す。
- **名前の制約**: CA 証明書に X.509 の Name Constraints を付け、`tct.local` の下しか出せないようにすれば、鍵が漏れたときの被害を小さくできる。Windows では、curl.exe（Schannel）、Go、Node、Python が制約を守った（6.4）。ブラウザが守るかは確かめていない。macOS と Linux も確かめていない。守らない環境があるなら、効き目は「守る環境では」に限られる。DNS の名前の制約は IP アドレスには及ばないので、kiri と同じく IP アドレスをすべて除外する。
- **有効期間**: サーバー証明書は短くし（398 日以下）、期限が近づいたら tct が出し直す。CA は長くしてよいが、作り直すと信頼ストアに登録し直すことになり、管理者権限がまた要る。
- **失効の確認**: Windows の curl.exe は証明書の失効を確認する。失効を調べる先（CRL、OCSP）のない試験用の証明書は、`--ssl-no-revoke` を付けないと通らなかった（6.4）。CA を信頼ストアに入れても止まるようなら、CRL を出すか、`--ssl-no-revoke` を案内するかを決める。
- **443 番ポート**: ルーターが 443 番で待ち受けられるか。Windows は、管理者でなくても `127.0.0.2:443` を開けた。`127.0.0.1:443` は kiri が使っているので、80 番と同じく `127.0.0.2` で待ち受ける（5.1）。macOS は `127.0.0.1:53` を開けなかったので、`127.0.0.1:443` も開けない見込み。そのときに別のポート（URL にポートが付く）にするか、ほかの方法を探すかは決めていない。Linux は 1024 番より下に権限が要る。
- **コンテナの中**: ホストの信頼ストアはコンテナに効かない。コンテナ同士を HTTPS でつなぐ必要があるなら、CA の証明書をコンテナに入れる仕組みが別に要る。DNS と同じく、Docker エイリアスの機能の要件として決める。

### 6.4 調査結果: Windows

**kiri の仕組み（参考）**

- kiri は `127.0.0.1:443` でも待ち受けている。証明書は、接続してきた名前ごとにその場で発行する（SAN はその名前だけ、ECDSA、有効期間は約 13 か月、用途はサーバー認証）。
- 発行元は「Kiri Local Certificate Authority」である（ECDSA、20 年、パスの長さは 0）。**名前制約**が付いていて、署名できるのは `kiri.local` と `kiri.localhost` の下の名前だけである。IP アドレスはすべて除外している。
- この機械では、この CA は Windows の信頼ストアに入っていない（ユーザーのストアにも、マシンのストアにもない）。`curl.exe https://x.kiri.local/` は `SEC_E_UNTRUSTED_ROOT` で失敗する。

**試したこと**

[tools/dnsprobe/https.go](../tools/dnsprobe/https.go) を、管理者ではない普通のプロセスとして動かした。

- CA の鍵はメモリの中にだけ置く。CA の証明書には、kiri と同じ形の名前制約を付けた（許可するのは `tct.local`、IP アドレスはすべて除外）。
- `127.0.0.2:443` では、接続してきた名前（SNI）ごとに証明書を発行する。クライアントが拒むかを見るために、制約の外の名前にも発行する。
- `127.0.0.2:8443` では、証明書 1 枚を使う。SAN には `*.tct.local` と `tct.local` の 2 つを書いた。

CA は信頼ストアに入れず、CA のファイルを各クライアントに直接渡した（理由は 6.5）。名前は `--resolve` などで `127.0.0.2` に向けた。

| 接続先 | curl.exe 8.22（Schannel、`--cacert`） | Go 1.27（`RootCAs`） | Node 26（`NODE_EXTRA_CA_CERTS`） | Python 3.15（`cafile`） |
|---|---|---|---|---|
| 名前ごと: `foo.tct.local` | 200 | 200 | 200 | つながった |
| 名前ごと: `a.b.tct.local` | 200 | 200 | 200 | つながった |
| 名前ごと: `foo.other.test`（制約の外） | 拒んだ（名前制約） | 拒んだ（名前制約） | 拒んだ（名前制約） | 拒んだ（名前制約） |
| ワイルドカード: `foo.tct.local` | 200 | 200 | 200 | つながった |
| ワイルドカード: `tct.local` | 200 | 200 | 200 | つながった |
| ワイルドカード: `a.b.tct.local` | 拒んだ（名前が合わない） | 拒んだ（名前が合わない） | 拒んだ（名前が合わない） | 拒んだ（名前が合わない） |

curl.exe の列は `--ssl-no-revoke` を付けた結果である（下の「分かったこと」）。

**分かったこと**

- **名前制約は 4 つとも守った**。Windows の証明書の検証（curl.exe の Schannel。エラーは `0x4000`、許可されていない名前制約）、Go、OpenSSL（Node と Python）のどれも、`tct.local` の外の名前の証明書を拒んだ。CA の鍵が漏れても、`tct.local` の外のサイトにはなりすませない。
- **ワイルドカードは 1 段しか覆わない**。`*.tct.local` の証明書は `a.b.tct.local` に使えない。名前ごとに発行すれば、何段の名前でも通る。
- **curl.exe は失効の確認で止まる**。`--ssl-no-revoke` を付けないと、6 つとも「the revocation status is unknown」で失敗した。試験用の証明書には、失効を調べる先（CRL、OCSP）を書いていない。CA を信頼ストアに入れたときも同じになるかは、確かめていない（6.5）。
- **Node は Windows の信頼ストアを読まない**。CA を渡さないと `UNABLE_TO_VERIFY_LEAF_SIGNATURE` で失敗した。エラーの文面は `--use-system-ca` を案内している。
- 管理者でなくても `127.0.0.2:443` を開けた（2.5）。

### 6.5 Windows で残っている確認

**CA を信頼ストアに入れる操作は、まだ試していない**。調査に使った Claude Code が、ルート証明書をストアに足す操作（`certutil -user -addstore Root`）を安全のために止めた。そのため、次のことが分かっていない。

- ユーザーのストア（`Cert:\CurrentUser\Root`）に入れるのに、6.2 の表のとおり管理者権限が要らないか。Windows が確認のダイアログを出すか。消すときはどうか。
- マシンのストア（`Cert:\LocalMachine\Root`）に入れる場合との違い（こちらは管理者権限が要るはず）。
- ストアに入れた CA を、Chrome と Edge が信頼するか。名前制約を守るか。
- ストアに入れた CA で、curl.exe が `--ssl-no-revoke` なしでつながるか。
- Node の `--use-system-ca` で通るか。
- Firefox（この機械に入っていない）。

試すときの手順:

```powershell
go run tools/dnsprobe/https.go -wild 127.0.0.2:8443 -ca $env:TEMP\tct-probe-ca.crt
certutil -user -addstore Root $env:TEMP\tct-probe-ca.crt
curl.exe --resolve foo.tct.local:443:127.0.0.2 https://foo.tct.local/
curl.exe --resolve foo.other.test:443:127.0.0.2 https://foo.other.test/   # 拒まれるはず
# 後片付け
certutil -user -delstore Root "tct probe CA (temporary)"
```

試験用の CA の鍵はプロセスのメモリにしかなく、プロセスを止めれば消える。CA の有効期間は 7 日にしてある。

## 7. 付録: 試験に使ったもの

[tools/dnsprobe](../tools/dnsprobe) に置いた。どれも `//go:build ignore` なので、`go run tools/dnsprobe/<file>.go` で 1 つずつ動かす。

- `dns.go`: 問い合わせを記録する最小の DNS サーバー（Go の標準ライブラリだけで書いた。`-addr` で待ち受けを変える。既定は `127.0.0.1:15353`。`-a` で A の答えを変える。既定は `127.0.0.1`）
- `lookup.go`: `net.DefaultResolver.LookupHost` で引いて、かかった時間を出すもの
- `http.go`: Host ヘッダを記録する HTTP サーバー（`-addr` で待ち受けを変える。既定は `127.0.0.1:18080`）
- `https.go`: 試験用の CA を作り、名前ごとの証明書（`-addr`、既定は `127.0.0.2:443`）とワイルドカードの証明書（`-wild`）で待ち受ける HTTPS サーバー。CA の証明書だけを `-ca` のファイルに書く。`-constrain` で名前制約を変える
