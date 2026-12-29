class LeanproxyMcp < Formula
  desc "LeanProxy-MCP - A lightweight token firewall for MCP servers"
  homepage "https://github.com/mmornati/leanproxy-mcp"
  license "MIT"

  version "1.5.0"

  on_macos do
    on_arm do
      url "https://github.com/mmornati/leanproxy-mcp/releases/download/v1.5.0/leanproxy-mcp_1.5.0_darwin_arm64.tar.gz"
      sha256 "5613f909c54c9f49557d231259bcecfe2f8430114465b374c81b7d39f7da67c3"
    end
    on_intel do
      url "https://github.com/mmornati/leanproxy-mcp/releases/download/v1.5.0/leanproxy-mcp_1.5.0_darwin_amd64.tar.gz"
      sha256 "834c5a9acf10f09d48b2bf9a36db1a70ceec21a65202abce4d3421480625a0e5"
    end
  end

  on_linux do
    on_arm do
      url "https://github.com/mmornati/leanproxy-mcp/releases/download/v1.5.0/leanproxy-mcp_1.5.0_linux_arm64.tar.gz"
      sha256 "a44dd6c58b00545be00a4589191f6eabe1eeb08cc3be4e5fe927dcae79e82190"
    end
    on_intel do
      url "https://github.com/mmornati/leanproxy-mcp/releases/download/v1.5.0/leanproxy-mcp_1.5.0_linux_amd64.tar.gz"
      sha256 "079b0ecbd1098709f720017362a171226c09820a33669e108344f87eb1555e81"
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
