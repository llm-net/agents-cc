-- 0063_devchat_model: devchat_chats 增 model 列——使用者给这个对话选的模型（CLI 自己报的可选模型 id，
-- 与终端里 /model 同一份）；空串 = 沿用 CLI 的缺省（gate 下发的缺省模型或使用者自己的配置）。
-- 每次拉起 CLI（含续接）后按它切换，所以续接后仍是所选的模型。
ALTER TABLE devchat_chats ADD COLUMN model TEXT NOT NULL DEFAULT '';
