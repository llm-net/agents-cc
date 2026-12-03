-- 0062_devtool_antigravity: api_key_devtool_configs 增第五个钉死账号列
-- antigravity_account_id（Google Antigravity 订阅，docs/firmware/dev-tools.md#antigravity）。
-- 列形状比照 0034 的四个既有列：NULL = 未授权，删账号时外键置空。
-- agent_accounts.provider 列本就无 CHECK，新 provider 不需要重建表。

ALTER TABLE api_key_devtool_configs
    ADD COLUMN antigravity_account_id INTEGER REFERENCES agent_accounts(id) ON DELETE SET NULL;
