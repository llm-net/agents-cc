-- 0065_devchat_images: 开发工作空间对话里随指令附上的图片（internal/devchat）。图片以协议自带的图片块内联
-- 交给节点上的 CLI，会话里原生保存一份；这里是设备上的显示副本，时间线上 user 事件的 meta.images 按 id
-- 引用，页面经 …/devchat/chats/{chat_id}/images/{image_id} 取回。随对话（进而随工作空间）级联删除。
CREATE TABLE devchat_images (
    id          INTEGER PRIMARY KEY,
    chat_id     TEXT NOT NULL REFERENCES devchat_chats(id) ON DELETE CASCADE,
    mime        TEXT NOT NULL,
    width       INTEGER NOT NULL DEFAULT 0,
    height      INTEGER NOT NULL DEFAULT 0,
    data        BLOB NOT NULL,
    created_at  TEXT NOT NULL
);
CREATE INDEX devchat_images_chat ON devchat_images (chat_id);
