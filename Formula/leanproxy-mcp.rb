class LeanproxyMcp < Formula
  desc "LeanProxy-MCP - A lightweight token firewall for MCP servers"
  homepage "https://github.com/mmornati/leanproxy-mcp"
  license "MIT"

  version "1.4.1"

  on_macos do
    on_arm do
      url "https://github.com/mmornati/leanproxy-mcp/releases/download/v1.4.1/leanproxy-mcp_1.4.1_darwin_arm64.tar.gz"
      sha256 "f2c043049ddebbdfa5dbe7167d6e1fee412ccc5730072a1501df6ed0b1097de4"
    end
    on_intel do
      url "https://github.com/mmornati/leanproxy-mcp/releases/download/v1.4.1/leanproxy-mcp_1.4.1_darwin_amd64.tar.gz"
      sha256 "c3e4d9dba8ec63ad8131b2308e89b916cb187958efd1e71de040acf9083ec106"
    end
  end

  on_linux do
    on_arm do
      url "https://github.com/mmornati/leanproxy-mcp/releases/download/v1.4.1/leanproxy-mcp_1.4.1_linux_arm64.tar.gz"
      sha256 "1e86696efff450efb9d275812ee5239ca79be841ee40337aca00c222a6701c42"
    end
    on_intel do
      url "https://github.com/mmornati/leanproxy-mcp/releases/download/v1.4.1/leanproxy-mcp_1.4.1_linux_amd64.tar.gz"
      sha256 "e28fab39256346ae7adc90a2007ef3b4acf312fa02fc43db47a3dee3cde1e206"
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
