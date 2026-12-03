-- 0064_devchat_effort: devchat_chats 增 effort 列——使用者给这个对话选的思考强度（CLI 自己报的、所选模型
-- 可选的档位 id，与终端里选的档位同一份）；空串 = 沿用模型的缺省档位。与 model 一样，每次拉起 CLI（含续接）
-- 后按它切换；换模型时新模型不支持这个档位就清空。
ALTER TABLE devchat_chats ADD COLUMN effort TEXT NOT NULL DEFAULT '';
