#!/bin/sh
# Writes the Homebrew formula of bacon, bacon-engine, to stdout, for the
# archives that macos/build.sh and linux/build.sh make.
#
#   packaging/homebrew/formula.sh VERSION URL SHA256SUMS
#
# URL is the directory with the archives, SHA256SUMS the file with their
# sums. A release writes the formula to the tap, shibukawa/homebrew-tap
# (.github/workflows/homebrew.yml).
set -eu
[ $# = 3 ] || { echo "usage: formula.sh VERSION URL SHA256SUMS" >&2; exit 2; }
version=$1 url=$2 sums=$3

sum() {
	s=$(awk -v f="$1" '$2 == f || $2 == "*" f { print $1 }' "$sums")
	[ -n "$s" ] || { echo "formula.sh: $sums has no $1" >&2; exit 1; }
	echo "$s"
}
macos=bacon-$version-macos-arm64.tar.gz
linux=bacon-$version-linux-x64.tar.gz
linux_arm=bacon-$version-linux-arm64.tar.gz
macos_sum=$(sum "$macos")
linux_sum=$(sum "$linux")
linux_arm_sum=$(sum "$linux_arm")

cat <<RUBY
# Written by the release of bacon (packaging/homebrew/formula.sh in
# shibukawa/bacon): the next release replaces changes made here.
class BaconEngine < Formula
  desc "Docker-compatible container runtime without a Linux kernel"
  homepage "https://github.com/shibukawa/bacon"
  version "$version"
  license "Apache-2.0"

  on_macos do
    depends_on arch: :arm64
    depends_on macos: :ventura
    on_arm do
      url "$url/$macos"
      sha256 "$macos_sum"
    end
  end

  on_linux do
    on_arm do
      url "$url/$linux_arm"
      sha256 "$linux_arm_sum"
    end
    on_intel do
      url "$url/$linux"
      sha256 "$linux_sum"
    end
  end

  conflicts_with "bacon", because: "both install a \`bacon\` binary"

  def install
    # bacon finds what it runs (docker-cli, bacon-stub) from where it is
    # itself; only bacon goes on PATH.
    libexec.install "bin", "docker-cli"
    libexec.install "lib", "libexec", "licenses" if OS.mac? # for --gpus and sound
    bin.install_symlink libexec/"bin/bacon"
    prefix.install "bacon.app" if OS.mac?
  end

  def caveats
    s = <<~EOS
      The command is bacon. The name docker stays Docker's own; to give it to bacon:
        bacon install docker
      Before you uninstall bacon-engine, undo what bacon set up for you:
        bacon serve stop; bacon service uninstall; bacon uninstall docker
    EOS
    on_macos do
      s += <<~EOS
        The app for the menu bar is bacon.app. To have it in Applications:
          ln -sfn #{opt_prefix}/bacon.app /Applications/bacon.app
      EOS
    end
    on_linux do
      s += <<~EOS
        bacon is faster when your user can open /dev/kvm. On most systems:
          sudo usermod -aG kvm \$USER   # then log in again
      EOS
    end
    s
  end

  test do
    assert_match version.to_s, shell_output("#{bin}/bacon version")
    assert_path_exists libexec/"docker-cli/bacon-docker"
  end
end
RUBY
