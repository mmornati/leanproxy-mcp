class LeanproxyMcp < Formula
  desc "LeanProxy-MCP - A lightweight token firewall for MCP servers"
  homepage "https://github.com/mmornati/leanproxy-mcp"
  license "MIT"

  version "1.3"

  on_macos do
    on_arm do
      url "https://github.com/mmornati/leanproxy-mcp/releases/download/v1.3/leanproxy-mcp_1.3_darwin_arm64.tar.gz"
      sha256 "7cc60b01387c6487d2c0b8cc7d2e3dc85fd4cb8b23027f2e03390d0e3456f023"
    end
    on_intel do
      url "https://github.com/mmornati/leanproxy-mcp/releases/download/v1.3/leanproxy-mcp_1.3_darwin_amd64.tar.gz"
      sha256 "a6e7ff65a8d9f47cbf9c772b55a1ef92c20321c71c55efbe0ddd484a172420fc"
    end
  end

  on_linux do
    on_arm do
      url "https://github.com/mmornati/leanproxy-mcp/releases/download/v1.3/leanproxy-mcp_1.3_linux_arm64.tar.gz"
      sha256 "ad5e08a2caf19ef0d3febcb87da28fd891c110ba316804e74e490ebb92f74f0a"
    end
    on_intel do
      url "https://github.com/mmornati/leanproxy-mcp/releases/download/v1.3/leanproxy-mcp_1.3_linux_amd64.tar.gz"
      sha256 "e95e3b41e73ed04fc966336bf80404e510acad11e8cb18723301cb70429a22bf"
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
