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
| `TRUST_PROXY` | 是否信任 `X-Forwarded-For` / `X-Real-IP`（位于反向代理后设为 `true`） | `false` |
| `CORS_ORIGIN` | `Access-Control-Allow-Origin` 响应头 | `*` |
