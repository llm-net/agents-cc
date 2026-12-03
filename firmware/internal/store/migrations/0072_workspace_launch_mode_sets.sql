-- 0072_workspace_launch_mode_sets: 开发工具的启动方式改成每个工具可勾选的一组（经 gate 与直接启动可以都勾）。
--   launch_modes  JSON 对象 {"<工具名>": ["gate", "direct"]}：数组里是这个工具在「新建终端或对话」里给出的方式（至少一种）；
--                 没写的工具两种都给。原来的单个字符串折成只含它的数组。
UPDATE workspaces
SET launch_modes = (
    SELECT json_group_object(key, CASE WHEN type = 'text' THEN json_array(value) ELSE json(value) END)
    FROM json_each(workspaces.launch_modes)
)
WHERE launch_modes <> '{}';
