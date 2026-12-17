class LeanproxyMcp < Formula
  desc "LeanProxy-MCP - A lightweight token firewall for MCP servers"
  homepage "https://github.com/mmornati/leanproxy-mcp"
  license "MIT"

  version "1.4"

  on_macos do
    on_arm do
      url "https://github.com/mmornati/leanproxy-mcp/releases/download/v1.4/leanproxy-mcp_1.4_darwin_arm64.tar.gz"
      sha256 "b42e674040477744cb440ea9787ee5f8bb9e0d41e3e66e7a6d0be6cacb23e60e"
    end
    on_intel do
      url "https://github.com/mmornati/leanproxy-mcp/releases/download/v1.4/leanproxy-mcp_1.4_darwin_amd64.tar.gz"
      sha256 "49be9964c1f8c3eb2657da9bb41cb65f9ff9899210285de4cc1e3cb7d2ff5699"
    end
  end

  on_linux do
    on_arm do
      url "https://github.com/mmornati/leanproxy-mcp/releases/download/v1.4/leanproxy-mcp_1.4_linux_arm64.tar.gz"
      sha256 "933ff61c2711c00123883a4f0834b6071b31c8653e4365867c4512631f76a2d2"
    end
    on_intel do
      url "https://github.com/mmornati/leanproxy-mcp/releases/download/v1.4/leanproxy-mcp_1.4_linux_amd64.tar.gz"
      sha256 "d9ea55f52dcc5531716edb7ee1650b84124a3abc462ca4e95e81f509dfcdbbeb"
    end
  end

  def install
    bin.install "leanproxy-mcp"
    generate_completions_from_executable(bin/"leanproxy-mcp", "completion")
  end

  test do
    system "#{bin}/leanproxy-mcp", "version"
  end
end
