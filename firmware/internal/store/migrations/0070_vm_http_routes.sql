-- 0070_vm_http_routes: Firecracker 节点上 VM 的 HTTP 路由（节点上的 HTTP 入口按 Host 把明文 HTTP 转给 VM 的某个端口）。
--   vm_http_routes  一行一个域名：发布到哪台 VM、转到 VM 里的哪个端口。域名在整台设备内唯一（前置代理把一个域名只转给
--                   一个节点，同名必是配错），是规范后的小写完整域名（vmd.NormalizeRouteHost）。VM 行删掉即随之删掉。
--                   真值在节点上（vmd 的 vms/<id>/http-routes.json），本表是设备侧的记录：改路由先经 vmd 写到节点，
--                   成功后整份替换这台 VM 的行。
CREATE TABLE vm_http_routes (
    host       TEXT PRIMARY KEY,
    vm_id      TEXT NOT NULL REFERENCES vm_instances(id) ON DELETE CASCADE,
    port       INTEGER NOT NULL CHECK (port BETWEEN 1 AND 65535),
    created_at TEXT NOT NULL
);
CREATE INDEX vm_http_routes_vm ON vm_http_routes (vm_id, host);
