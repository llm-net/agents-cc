package agenthost

import "time"

// SetTimeouts 把每一跳的拨号与握手上限调短，只在测试构建里存在：握手看门狗的用例不必等满 15 秒。
func SetTimeouts(m *Manager, dial, handshake time.Duration) {
	m.dialTimeout, m.handshakeTimeout = dial, handshake
}
