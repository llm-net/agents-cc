-- 0071_workspace_launch_modes: 开发 / 项目工作空间里每个开发工具的启动方式（工具配置里设，新建终端或对话照它启动）。
--   launch_modes  JSON 对象 {"<工具名>": "gate" | "direct"}：gate = 经主机上的 gate（gate <tool>），direct = 直接运行工具
--                 自己的程序。没写的工具按缺省（主机上 gate 就绪时经 gate，否则直接启动），由界面判。
ALTER TABLE workspaces ADD COLUMN launch_modes TEXT NOT NULL DEFAULT '{}';
