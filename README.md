# inline-chat-room

一行代码给任意 HTML 页面加上轻量级悬浮聊天室（零外部前端依赖，Shadow DOM 隔离，Go + SQLite 单二进制后端）。

## 快速接入

```html
<script src="https://your-host.example.com/loader.js"></script>
```

## 环境变量

| 变量 | 说明 | 默认值 |
| --- | --- | --- |
| `APP_HOST` | 服务对外访问地址（用于注入 `loader.js` / `widget.js`） | `http://localhost:8765` |
| `LISTEN_ADDR` | HTTP 监听地址 | `:8765` |
| `ADMIN_PASSWORD` | 后台管理密码；**留空则禁用后台接口** | 空（禁用） |
| `IP_HASH_SALT` | IP 匿名哈希的 HMAC 密钥；建议固定配置 | 启动时随机生成 |
| `UPLOAD_URL` | 可选图床上传地址（raw body PUT）；留空则隐藏图片上传功能 | 空（关闭） |
| `CORS_ORIGIN` | `Access-Control-Allow-Origin` 响应头 | `*` |

## 公告（广告弹窗）

- 公告文案在后台 `/` 编辑，非空时**默认自动以“已打开的聊天窗”形态弹出**（未登录游客看到欢迎/登录页 + 顶部公告，已登录用户看到聊天记录 + 顶部公告）。
- **每条公告每个浏览器只自动弹一次**：弹出即写 `localStorage.chat_ad_dismissed_at = 当前 updated_at`（用户点聊天窗右上角 × 或公告条 × 也是同一标志）；刷新不会重复弹。管理员更新公告（`updated_at` 变新）后，每个浏览器会再自动弹一次。
- 弹过/点掉之后只剩悬浮球（最高 z-index，始终在最上层）；公告更新时悬浮球亮红点，用户手动点开聊天窗时公告条仍固定在窗口顶部。
- 插图格式：在公告文本里写 Markdown 图片语法 `![说明](https://图片链接)`；为兼容旧公告，裸图片 URL（以 png/jpg/jpeg/gif/webp/bmp/avif 结尾）也自动渲染为图片；只放行 http(s)，不解析 HTML。
