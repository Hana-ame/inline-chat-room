(function () {
  "use strict";
  if (document.getElementById("inline-chat-widget-host")) return;

  const SERVER_URL = "__API_HOST__";
  const RAW_UPLOAD_URL = "__UPLOAD_URL__";
  const UPLOAD_URL =
    RAW_UPLOAD_URL && RAW_UPLOAD_URL !== "__UPLOAD_URL__" ? RAW_UPLOAD_URL : "";

  let UPLOAD_ORIGIN = "";
  if (UPLOAD_URL) {
    try {
      UPLOAD_ORIGIN = new URL(UPLOAD_URL).origin;
    } catch (_) {
      UPLOAD_ORIGIN = "";
    }
  }

  const IMAGE_EXT_RE = /\.(png|jpe?g|gif|webp|bmp|avif)(\?\S*)?$/i;
  const ANNOUNCE_URL_STOP = /[，。；：！？、）\]】」』"'…]/;
  const ANNOUNCE_TRAILING_PUNCT = /[.,;:!?]+$/;

  const generateUUID = () => {
    if (typeof crypto !== "undefined" && typeof crypto.randomUUID === "function") {
      return crypto.randomUUID();
    }
    return "xxxxxxxx-xxxx-4xxx-yxxx-xxxxxxxxxxxx".replace(/[xy]/g, (c) => {
      const r = (Math.random() * 16) | 0;
      return (c === "x" ? r : (r & 0x3) | 0x8).toString(16);
    });
  };

  // 仅信任已配置图床域名的图片链接，避免任意外链跟踪像素泄露用户 IP/UA
  const isTrustedImageUrl = (content) => {
    if (!UPLOAD_ORIGIN || typeof content !== "string") return false;
    if (!/^https?:\/\/\S+$/i.test(content) || !IMAGE_EXT_RE.test(content)) {
      return false;
    }
    try {
      return new URL(content).origin === UPLOAD_ORIGIN;
    } catch (_) {
      return false;
    }
  };

  const splitAnnounceBareUrl = (token) => {
    const stop = token.search(ANNOUNCE_URL_STOP);
    let url = stop >= 0 ? token.slice(0, stop) : token;
    let tail = stop >= 0 ? token.slice(stop) : "";
    const trailing = url.match(ANNOUNCE_TRAILING_PUNCT);
    if (trailing) {
      tail = trailing[0] + tail;
      url = url.slice(0, -trailing[0].length);
    }
    return { url, tail };
  };

  const appendAnnouncementImage = (container, url, alt) => {
    if (!/^https?:\/\/\S+$/i.test(url)) {
      container.appendChild(document.createTextNode(alt || url));
      return;
    }
    const a = document.createElement("a");
    a.href = url;
    a.target = "_blank";
    a.rel = "noopener noreferrer";
    const img = document.createElement("img");
    img.src = url;
    img.alt = alt || "图片";
    img.loading = "lazy";
    img.referrerPolicy = "no-referrer";
    a.appendChild(img);
    container.appendChild(a);
  };

  // 公告/广告插图：Markdown 图片语法 ![说明](https://图片)；
  // 兼容裸图片 URL（带图片扩展名）自动成图；只放行 http(s)，不解析 HTML。
  const renderAnnouncementNodes = (container, text) => {
    container.textContent = "";
    if (!text) return;
    const src = String(text);
    const re =
      /!\[([^\]\n]*)\]\((https?:\/\/[^\s)]+)\)|\[([^\]\n]+)\]\((https?:\/\/[^\s)]+)\)|https?:\/\/[^\s]+|\r?\n/g;
    let last = 0;
    let m;
    while ((m = re.exec(src)) !== null) {
      if (m.index > last) {
        container.appendChild(document.createTextNode(src.slice(last, m.index)));
      }
      if (m[0] === "\n" || m[0] === "\r\n") {
        container.appendChild(document.createElement("br"));
      } else if (m[1] !== undefined) {
        appendAnnouncementImage(container, m[2], m[1]);
      } else if (m[3] !== undefined) {
        const a = document.createElement("a");
        a.href = m[4];
        a.target = "_blank";
        a.rel = "noopener noreferrer";
        a.textContent = m[3];
        container.appendChild(a);
      } else {
        const { url, tail } = splitAnnounceBareUrl(m[0]);
        if (/^https?:\/\//i.test(url) && IMAGE_EXT_RE.test(url)) {
          appendAnnouncementImage(container, url, "");
        } else {
          const a = document.createElement("a");
          a.href = url;
          a.target = "_blank";
          a.rel = "noopener noreferrer";
          a.textContent = url;
          container.appendChild(a);
        }
        if (tail) container.appendChild(document.createTextNode(tail));
      }
      last = re.lastIndex;
    }
    if (last < src.length) {
      container.appendChild(document.createTextNode(src.slice(last)));
    }
  };

  // --- 状态 ---
  let sessionID = localStorage.getItem("chat_session_id");
  if (!sessionID) {
    sessionID = generateUUID();
    localStorage.setItem("chat_session_id", sessionID);
  }

  let username = localStorage.getItem("chat_username") || "";
  let isLoggedIn = !!username;
  let isOpen = false;
  let isSending = false;
  let loadingHistory = false;
  let hasMoreHistory = true;
  let messages = [];
  const messageIds = new Set();
  let lastId = 0;
  let pollAbort = null;

  let announcement = "";
  let annUpdatedAt = 0;
  let annSeen = parseInt(localStorage.getItem("chat_ann_seen") || "0", 10);
  // 广告弹窗：每条公告版本（updated_at）每个浏览器只自动弹一次。
  // 弹出/点掉即把当前 updated_at 记进 chat_ad_dismissed_at，刷新不重复弹；
  // 后台更新公告后 updated_at 变新，会再次自动弹一次。
  let adDismissedAt = parseInt(localStorage.getItem("chat_ad_dismissed_at") || "0", 10);
  let annClosed = false;

  const ballSize = 48;
  let pos = {
    x: Math.max(0, window.innerWidth - 70),
    y: Math.max(0, window.innerHeight - 100),
  };

  const randomDefaultName = "动漫高手" + Math.random().toString(36).substring(2, 6);

  // --- Shadow DOM 挂载 ---
  const host = document.createElement("div");
  host.id = "inline-chat-widget-host";
  const shadow = host.attachShadow({ mode: "open" });

  const style = document.createElement("style");
  style.textContent = `
    :host {
      all: initial;
      font-family: -apple-system, BlinkMacSystemFont, "Segoe UI", Roboto, "Helvetica Neue", Arial, sans-serif;
      font-size: 14px;
      color: #333;
      line-height: 1.5;
    }
    * { box-sizing: border-box; }
    .hidden { display: none !important; }
    .ball {
      position: fixed;
      width: 48px;
      height: 48px;
      border-radius: 50%;
      background: #007bff;
      color: #fff;
      display: flex;
      align-items: center;
      justify-content: center;
      cursor: pointer;
      z-index: 2147483647;
      box-shadow: 0 4px 10px rgba(0,0,0,0.3);
      user-select: none;
      touch-action: none;
      opacity: 0.65;
      transition: opacity 0.2s, transform 0.1s;
    }
    .ball:hover, .ball.active { opacity: 1; }
    .ball.dragging { opacity: 1; transform: scale(1.08); cursor: grabbing; }
    .badge {
      position: absolute;
      top: 2px;
      right: 2px;
      width: 12px;
      height: 12px;
      border-radius: 50%;
      background: #e5484d;
      border: 2px solid #fff;
    }
    .win {
      position: fixed;
      width: 350px;
      height: 500px;
      background: #fff;
      border-radius: 12px;
      box-shadow: 0 5px 25px rgba(0,0,0,0.2);
      z-index: 2147483646;
      display: flex;
      flex-direction: column;
      overflow: hidden;
      border: 1px solid #ddd;
      text-align: left;
    }
    .win.mobile {
      top: 0 !important;
      left: 0 !important;
      right: 0;
      bottom: 0;
      width: auto;
      height: auto;
      border-radius: 0;
      border: none;
    }
    .header {
      padding: 10px 15px;
      border-bottom: 1px solid #eee;
      display: flex;
      justify-content: space-between;
      align-items: center;
      background: #f8f9fa;
      min-height: 46px;
    }
    .title { font-weight: bold; font-size: 15px; color: #333; margin: 0; }
    .header-right { display: flex; align-items: center; gap: 14px; }
    .icon-btn {
      background: none;
      border: none;
      padding: 0;
      cursor: pointer;
      display: flex;
      align-items: center;
      justify-content: center;
      color: #666;
    }
    .icon-btn:hover { color: #111; }
    .ann {
      padding: 8px 12px;
      background: #fff7ed;
      border-bottom: 1px solid #fed7aa;
      color: #9a3412;
      font-size: 13px;
      display: flex;
      align-items: flex-start;
      gap: 8px;
    }
    .ann-text { flex: 1; word-break: break-word; min-width: 0; }
    .ann-text a { color: #c2410c; text-decoration: underline; word-break: break-all; }
    .ann-text a img {
      display: block;
      max-width: 100%;
      max-height: 200px;
      margin: 6px 0;
      border-radius: 8px;
      border: none;
    }
    .ann-close {
      background: none;
      border: none;
      cursor: pointer;
      font-size: 15px;
      color: #9a3412;
      line-height: 1;
      padding: 0 2px;
    }
    .login {
      flex: 1;
      display: flex;
      flex-direction: column;
      justify-content: center;
      align-items: center;
      gap: 16px;
      padding: 20px;
    }
    .login h3 { margin: 0; font-size: 18px; }
    .login p { margin: 0; color: #666; font-size: 13px; }
    .chat-area {
      flex: 1;
      overflow-y: auto;
      padding: 15px;
      display: flex;
      flex-direction: column;
      gap: 10px;
      background: #fff;
    }
    .history-tip { text-align: center; font-size: 12px; color: #999; }
    .msg-row { display: flex; flex-direction: column; align-items: flex-start; }
    .msg-row.me { align-items: flex-end; }
    .username {
      font-size: 11px;
      color: #666;
      margin: 0 0 2px 4px;
      cursor: help;
    }
    .bubble {
      padding: 10px 14px;
      border-radius: 12px;
      max-width: 85%;
      word-break: break-word;
      white-space: pre-wrap;
      font-size: 14px;
      line-height: 1.4;
      background: #f1f0f0;
      color: #111;
    }
    .msg-row.me .bubble { background: #007bff; color: #fff; }
    .bubble.img-bubble { padding: 4px; }
    .bubble img {
      max-width: 100%;
      max-height: 220px;
      border-radius: 6px;
      display: block;
      cursor: pointer;
    }
    .input-bar {
      padding: 10px;
      border-top: 1px solid #eee;
      display: flex;
      gap: 8px;
      background: #fff;
      align-items: center;
    }
    .text-input {
      flex: 1;
      padding: 10px 14px;
      border: 1px solid #ddd;
      border-radius: 20px;
      outline: none;
      background: #fff;
      color: #333;
      font-size: 14px;
      min-width: 0;
    }
    .text-input:focus { border-color: #007bff; }
    .btn {
      padding: 0 18px;
      height: 38px;
      border: none;
      border-radius: 20px;
      font-weight: bold;
      font-size: 14px;
      cursor: pointer;
      background: #007bff;
      color: #fff;
      flex: none;
    }
    .btn:disabled { background: #ccc; cursor: not-allowed; }
    .btn-upload {
      background: #f1f0f0;
      color: #333;
      padding: 0 10px;
      height: 36px;
    }
  `;
  shadow.appendChild(style);

  // --- DOM 构建 ---
  const winEl = document.createElement("div");
  winEl.className = "win hidden";

  // Header
  const headerEl = document.createElement("div");
  headerEl.className = "header";
  const titleEl = document.createElement("span");
  titleEl.className = "title";
  titleEl.textContent = "群聊";
  const headerRight = document.createElement("div");
  headerRight.className = "header-right";

  const settingsBtn = document.createElement("button");
  settingsBtn.className = "icon-btn";
  settingsBtn.title = "修改昵称";
  settingsBtn.innerHTML =
    '<svg width="18" height="18" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="2" stroke-linecap="round" stroke-linejoin="round"><circle cx="12" cy="12" r="3"></circle><path d="M19.4 15a1.65 1.65 0 0 0 .33 1.82l.06.06a2 2 0 0 1 0 2.83 2 2 0 0 1-2.83 0l-.06-.06a1.65 1.65 0 0 0-1.82-.33 1.65 1.65 0 0 0-1 1.51V21a2 2 0 0 1-2 2 2 2 0 0 1-2-2v-.09A1.65 1.65 0 0 0 9 19.4a1.65 1.65 0 0 0-1.82.33l-.06.06a2 2 0 0 1-2.83 0 2 2 0 0 1 0-2.83l.06-.06a1.65 1.65 0 0 0 .33-1.82 1.65 1.65 0 0 0-1.51-1H3a2 2 0 0 1-2-2 2 2 0 0 1 2-2h.09A1.65 1.65 0 0 0 4.6 9a1.65 1.65 0 0 0-.33-1.82l-.06-.06a2 2 0 0 1 0-2.83 2 2 0 0 1 2.83 0l.06.06a1.65 1.65 0 0 0 1.82.33H9a1.65 1.65 0 0 0 1-1.51V3a2 2 0 0 1 2-2 2 2 0 0 1 2 2v.09a1.65 1.65 0 0 0 1 1.51 1.65 1.65 0 0 0 1.82-.33l.06-.06a2 2 0 0 1 2.83 0 2 2 0 0 1 0 2.83l-.06.06a1.65 1.65 0 0 0-.33 1.82V9a1.65 1.65 0 0 0 1.51 1H21a2 2 0 0 1 2 2 2 2 0 0 1-2 2h-.09a1.65 1.65 0 0 0-1.51 1z"></path></svg>';

  const closeBtn = document.createElement("button");
  closeBtn.className = "icon-btn";
  closeBtn.title = "关闭";
  closeBtn.innerHTML =
    '<svg width="20" height="20" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="2" stroke-linecap="round" stroke-linejoin="round"><line x1="18" y1="6" x2="6" y2="18"></line><line x1="6" y1="6" x2="18" y2="18"></line></svg>';

  headerRight.appendChild(settingsBtn);
  headerRight.appendChild(closeBtn);
  headerEl.appendChild(titleEl);
  headerEl.appendChild(headerRight);
  winEl.appendChild(headerEl);

  // Announcement bar
  const annEl = document.createElement("div");
  annEl.className = "ann hidden";
  const annTextEl = document.createElement("span");
  annTextEl.className = "ann-text";
  const annCloseBtn = document.createElement("button");
  annCloseBtn.className = "ann-close";
  annCloseBtn.title = "关闭公告";
  annCloseBtn.textContent = "×";
  annEl.appendChild(annTextEl);
  annEl.appendChild(annCloseBtn);
  winEl.appendChild(annEl);

  // Login Screen
  const loginEl = document.createElement("div");
  loginEl.className = "login hidden";
  const loginH3 = document.createElement("h3");
  loginH3.textContent = "👋 欢迎";
  const loginP = document.createElement("p");
  loginP.textContent = "请输入昵称";
  const nameInput = document.createElement("input");
  nameInput.type = "text";
  nameInput.className = "text-input";
  nameInput.style.width = "80%";
  nameInput.style.flex = "none";
  nameInput.style.textAlign = "center";
  nameInput.maxLength = 32;
  nameInput.placeholder = randomDefaultName;
  nameInput.value = username;
  const loginBtn = document.createElement("button");
  loginBtn.className = "btn";
  loginBtn.textContent = "开始聊天";
  loginEl.appendChild(loginH3);
  loginEl.appendChild(loginP);
  loginEl.appendChild(nameInput);
  loginEl.appendChild(loginBtn);
  winEl.appendChild(loginEl);

  // Chat Area
  const chatAreaEl = document.createElement("div");
  chatAreaEl.className = "chat-area hidden";
  const historyTipEl = document.createElement("div");
  historyTipEl.className = "history-tip hidden";
  historyTipEl.textContent = "加载历史...";
  const msgContainerEl = document.createElement("div");
  msgContainerEl.style.display = "flex";
  msgContainerEl.style.flexDirection = "column";
  msgContainerEl.style.gap = "10px";
  const msgEndEl = document.createElement("div");
  chatAreaEl.appendChild(historyTipEl);
  chatAreaEl.appendChild(msgContainerEl);
  chatAreaEl.appendChild(msgEndEl);
  winEl.appendChild(chatAreaEl);

  // Input Bar
  const inputBarEl = document.createElement("div");
  inputBarEl.className = "input-bar hidden";

  let uploadBtn = null;
  let fileInput = null;
  if (UPLOAD_URL) {
    uploadBtn = document.createElement("button");
    uploadBtn.className = "btn btn-upload";
    uploadBtn.title = "上传图片";
    uploadBtn.textContent = "🖼";

    fileInput = document.createElement("input");
    fileInput.type = "file";
    fileInput.accept = "image/*";
    fileInput.className = "hidden";

    inputBarEl.appendChild(uploadBtn);
    inputBarEl.appendChild(fileInput);
  }

  const msgInput = document.createElement("input");
  msgInput.type = "text";
  msgInput.className = "text-input";
  msgInput.maxLength = 2000;
  msgInput.placeholder = UPLOAD_URL ? "输入消息...（输入框内可粘贴图片）" : "输入消息...";

  const sendBtn = document.createElement("button");
  sendBtn.className = "btn";
  sendBtn.textContent = "发送";
  sendBtn.disabled = true;

  inputBarEl.appendChild(msgInput);
  inputBarEl.appendChild(sendBtn);
  winEl.appendChild(inputBarEl);

  // Floating Ball
  const ballEl = document.createElement("div");
  ballEl.className = "ball";
  const ballIconEl = document.createElement("span");
  ballIconEl.style.display = "flex";
  const badgeEl = document.createElement("div");
  badgeEl.className = "badge hidden";
  ballEl.appendChild(ballIconEl);
  ballEl.appendChild(badgeEl);

  const SVG_CHAT =
    '<svg width="20" height="20" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="2" stroke-linecap="round" stroke-linejoin="round"><path d="M21 15a2 2 0 0 1-2 2H7l-4 4V5a2 2 0 0 1 2-2h14a2 2 0 0 1 2 2z"></path></svg>';
  const SVG_CLOSE =
    '<svg width="20" height="20" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="2" stroke-linecap="round" stroke-linejoin="round"><line x1="18" y1="6" x2="6" y2="18"></line><line x1="6" y1="6" x2="18" y2="18"></line></svg>';

  shadow.appendChild(winEl);
  shadow.appendChild(ballEl);

  // --- UI 更新逻辑 ---
  const isMobile = () => window.innerWidth <= 768;

  const updatePositions = () => {
    pos.x = Math.max(0, Math.min(pos.x, window.innerWidth - ballSize));
    pos.y = Math.max(0, Math.min(pos.y, window.innerHeight - ballSize));
    ballEl.style.left = pos.x + "px";
    ballEl.style.top = pos.y + "px";

    if (isMobile()) {
      winEl.classList.add("mobile");
    } else {
      winEl.classList.remove("mobile");
      const w = 350,
        h = 500,
        gap = 15;
      let left = pos.x - w + ballSize;
      let top = pos.y - h - gap;
      if (left < 0) left = pos.x;
      if (top < 0) top = pos.y + ballSize + gap;
      left = Math.max(8, Math.min(left, window.innerWidth - w - 8));
      top = Math.max(8, Math.min(top, window.innerHeight - h - 8));
      winEl.style.left = left + "px";
      winEl.style.top = top + "px";
    }
  };

  const updateAnnouncementUI = () => {
    const visible = !!announcement && !annClosed;
    annEl.classList.toggle("hidden", !visible);
    if (visible) renderAnnouncementNodes(annTextEl, announcement);

    const unread = annUpdatedAt > annSeen;
    badgeEl.classList.toggle("hidden", isOpen || !unread);
  };

  const updateSendButton = () => {
    sendBtn.disabled = isSending || !msgInput.value.trim();
    sendBtn.textContent = isSending ? "..." : "发送";
    msgInput.disabled = isSending;
    if (uploadBtn) {
      uploadBtn.disabled = isSending;
      uploadBtn.textContent = isSending ? "…" : "🖼";
    }
  };

  const renderView = () => {
    winEl.classList.toggle("hidden", !isOpen);
    ballEl.classList.toggle("active", isOpen);
    ballIconEl.innerHTML = isOpen ? SVG_CLOSE : SVG_CHAT;
    settingsBtn.classList.toggle("hidden", !isLoggedIn);
    loginEl.classList.toggle("hidden", isLoggedIn);
    chatAreaEl.classList.toggle("hidden", !isLoggedIn);
    inputBarEl.classList.toggle("hidden", !isLoggedIn);
    updateAnnouncementUI();
    updatePositions();
    if (isOpen && !isLoggedIn) {
      nameInput.value = username;
      nameInput.focus();
    }
  };

  const createMessageNode = (m) => {
    const isMe = m.session_id === sessionID;
    const row = document.createElement("div");
    row.className = "msg-row" + (isMe ? " me" : "");
    row.dataset.id = String(m.id);

    if (!isMe) {
      const userEl = document.createElement("span");
      userEl.className = "username";
      userEl.textContent = m.username;
      userEl.title = `ID: ${m.ip_hash || ""}\nUA: ${m.ua || ""}\nRef: ${m.referer || ""}`;
      row.appendChild(userEl);
    }

    const bubble = document.createElement("div");
    bubble.className = "bubble";

    if (isTrustedImageUrl(m.content)) {
      bubble.classList.add("img-bubble");
      const img = document.createElement("img");
      img.src = m.content;
      img.alt = "图片";
      img.loading = "lazy";
      img.addEventListener("click", () => {
        window.open(m.content, "_blank", "noopener,noreferrer");
      });
      bubble.appendChild(img);
    } else {
      bubble.textContent = m.content;
    }

    row.appendChild(bubble);
    return row;
  };

  const scrollToBottom = (smooth) => {
    msgEndEl.scrollIntoView({ behavior: smooth ? "smooth" : "auto" });
  };

  const isNearBottom = () => {
    return chatAreaEl.scrollHeight - chatAreaEl.scrollTop - chatAreaEl.clientHeight < 120;
  };

  const appendMessages = (list, forceScroll) => {
    const shouldScroll = forceScroll || isNearBottom();
    let added = 0;
    for (const m of list) {
      if (!m || messageIds.has(m.id)) continue;
      messageIds.add(m.id);
      messages.push(m);
      if (m.id > lastId) lastId = m.id;
      msgContainerEl.appendChild(createMessageNode(m));
      added++;
    }
    if (added > 0 && shouldScroll) {
      scrollToBottom(true);
    }
  };

  const prependMessages = (list) => {
    const prevHeight = chatAreaEl.scrollHeight;
    const frag = document.createDocumentFragment();
    const fresh = [];
    for (const m of list) {
      if (!m || messageIds.has(m.id)) continue;
      messageIds.add(m.id);
      fresh.push(m);
      frag.appendChild(createMessageNode(m));
    }
    if (fresh.length > 0) {
      messages = fresh.concat(messages);
      msgContainerEl.insertBefore(frag, msgContainerEl.firstChild);
      chatAreaEl.scrollTop = chatAreaEl.scrollHeight - prevHeight;
    }
  };

  // --- 网络逻辑 ---
  const loadData = async (params, signal) => {
    try {
      const qs = new URLSearchParams(params).toString();
      const resp = await fetch(`${SERVER_URL}/api/messages?${qs}`, { signal });
      if (!resp.ok) return [];
      const data = await resp.json();
      return Array.isArray(data) ? data : [];
    } catch (_) {
      return [];
    }
  };

  const stopPoll = () => {
    if (pollAbort) {
      pollAbort.abort();
      pollAbort = null;
    }
  };

  const startChatSession = async () => {
    stopPoll();
    if (!isOpen || !isLoggedIn) return;

    const controller = new AbortController();
    pollAbort = controller;
    const { signal } = controller;

    messages = [];
    messageIds.clear();
    msgContainerEl.textContent = "";
    lastId = 0;
    hasMoreHistory = true;

    const initial = await loadData({ limit: 20 }, signal);
    if (signal.aborted) return;
    appendMessages(initial, true);
    scrollToBottom(false);

    while (!signal.aborted) {
      try {
        const resp = await fetch(
          `${SERVER_URL}/api/poll?after_id=${lastId}&timeout=25`,
          { signal }
        );
        if (signal.aborted) return;
        if (!resp.ok) throw new Error("HTTP " + resp.status);
        const newMsgs = await resp.json();
        if (Array.isArray(newMsgs) && newMsgs.length > 0) {
          appendMessages(newMsgs, false);
        }
      } catch (e) {
        if (signal.aborted) return;
        await new Promise((r) => setTimeout(r, 3000));
      }
    }
  };

  const handleLoadHistory = async () => {
    if (!hasMoreHistory || loadingHistory || messages.length === 0) return;
    loadingHistory = true;
    historyTipEl.classList.remove("hidden");
    const oldMsgs = await loadData({ before_id: messages[0].id, limit: 20 });
    if (oldMsgs.length < 20) hasMoreHistory = false;
    prependMessages(oldMsgs);
    loadingHistory = false;
    historyTipEl.classList.add("hidden");
  };

  const sendMessage = async (content) => {
    const trimmed = String(content || "").trim();
    if (!trimmed || isSending) return;
    isSending = true;
    updateSendButton();
    try {
      const resp = await fetch(`${SERVER_URL}/api/send`, {
        method: "POST",
        headers: { "Content-Type": "application/json" },
        body: JSON.stringify({
          session_id: sessionID,
          username,
          content: trimmed,
        }),
      });
      if (!resp.ok) throw new Error("发送失败 (" + resp.status + ")");
      const saved = await resp.json();
      // 立刻渲染并滚动，不再依赖 200ms 魔法延迟
      appendMessages([saved], true);
      msgInput.value = "";
    } catch (e) {
      console.error("send error:", e);
    } finally {
      isSending = false;
      updateSendButton();
    }
  };

  const uploadImage = async (file) => {
    if (!UPLOAD_URL || !file || isSending) return;
    isSending = true;
    updateSendButton();
    try {
      const fileName = encodeURIComponent(file.name || "image.png");
      const resp = await fetch(`${UPLOAD_URL}/${fileName}`, {
        method: "PUT",
        headers: { "Content-Type": file.type || "application/octet-stream" },
        body: file,
      });
      if (!resp.ok) throw new Error("upload failed: " + resp.status);
      const data = await resp.json();
      if (!data || !data.url) throw new Error("upload response missing url");

      const sendResp = await fetch(`${SERVER_URL}/api/send`, {
        method: "POST",
        headers: { "Content-Type": "application/json" },
        body: JSON.stringify({
          session_id: sessionID,
          username,
          content: data.url,
        }),
      });
      if (sendResp.ok) {
        const saved = await sendResp.json();
        appendMessages([saved], true);
      }
    } catch (e) {
      console.error("image upload error:", e);
      alert("图片上传失败：" + (e.message || e));
    } finally {
      isSending = false;
      updateSendButton();
    }
  };

  // --- 事件绑定 ---
  // Pointer Events 拖拽：统一 PC/移动端，无 500ms 冷却 hack
  let dragging = false;
  let moved = false;
  let dragStart = { x: 0, y: 0 };
  let initialPos = { x: 0, y: 0 };

  ballEl.addEventListener("pointerdown", (e) => {
    dragging = true;
    moved = false;
    dragStart = { x: e.clientX, y: e.clientY };
    initialPos = { x: pos.x, y: pos.y };
    ballEl.setPointerCapture(e.pointerId);
    ballEl.classList.add("dragging");
  });

  ballEl.addEventListener("pointermove", (e) => {
    if (!dragging) return;
    const dx = e.clientX - dragStart.x;
    const dy = e.clientY - dragStart.y;
    if (Math.hypot(dx, dy) > 4) moved = true;
    pos.x = initialPos.x + dx;
    pos.y = initialPos.y + dy;
    updatePositions();
  });

  const endDrag = (e) => {
    if (!dragging) return;
    dragging = false;
    ballEl.classList.remove("dragging");
    if (ballEl.hasPointerCapture(e.pointerId)) {
      ballEl.releasePointerCapture(e.pointerId);
    }
    if (!moved) {
      toggleOpen(!isOpen);
    }
  };
  ballEl.addEventListener("pointerup", endDrag);
  ballEl.addEventListener("pointercancel", endDrag);

  const toggleOpen = (next) => {
    isOpen = next;
    if (isOpen && annUpdatedAt > annSeen) {
      annSeen = annUpdatedAt;
      localStorage.setItem("chat_ann_seen", String(annSeen));
    }
    renderView();
    if (isOpen && isLoggedIn) {
      startChatSession();
    } else {
      stopPoll();
    }
  };

  // 把“当前公告版本”记为已展示/已点掉：同版本不再自动弹，公告更新（updated_at 变新）后会再弹一次
  const dismissAnnouncementAd = () => {
    if (!annUpdatedAt || annUpdatedAt <= adDismissedAt) return;
    adDismissedAt = annUpdatedAt;
    localStorage.setItem("chat_ad_dismissed_at", String(adDismissedAt));
  };

  closeBtn.addEventListener("click", () => {
    dismissAnnouncementAd();
    toggleOpen(false);
  });
  annCloseBtn.addEventListener("click", () => {
    annClosed = true;
    dismissAnnouncementAd();
    updateAnnouncementUI();
  });

  settingsBtn.addEventListener("click", () => {
    isLoggedIn = false;
    stopPoll();
    renderView();
  });

  const handleLoginSubmit = () => {
    const finalName = nameInput.value.trim() || randomDefaultName;
    username = finalName;
    localStorage.setItem("chat_username", username);
    isLoggedIn = true;
    renderView();
    startChatSession();
  };
  loginBtn.addEventListener("click", handleLoginSubmit);
  nameInput.addEventListener("keydown", (e) => {
    if (e.key === "Enter") handleLoginSubmit();
  });

  chatAreaEl.addEventListener("scroll", () => {
    if (chatAreaEl.scrollTop === 0) handleLoadHistory();
  });

  msgInput.addEventListener("input", updateSendButton);
  msgInput.addEventListener("keydown", (e) => {
    if (e.key === "Enter" && !e.isComposing) {
      e.preventDefault();
      sendMessage(msgInput.value);
    }
  });
  sendBtn.addEventListener("click", () => sendMessage(msgInput.value));

  if (uploadBtn && fileInput) {
    uploadBtn.addEventListener("click", () => fileInput.click());
    fileInput.addEventListener("change", (e) => {
      const file = e.target.files && e.target.files[0];
      if (file) uploadImage(file);
      e.target.value = "";
    });
    // 仅在聊天输入框内粘贴图片时触发，绝不劫持宿主页面的 Ctrl+V
    msgInput.addEventListener("paste", (e) => {
      const items = e.clipboardData && e.clipboardData.items;
      if (!items) return;
      for (let i = 0; i < items.length; i++) {
        const it = items[i];
        if (it.kind === "file" && it.type && it.type.indexOf("image/") === 0) {
          const file = it.getAsFile();
          if (file) {
            e.preventDefault();
            uploadImage(file);
          }
          break;
        }
      }
    });
  }

  window.addEventListener("resize", updatePositions);

  // 拉取公告
  fetch(`${SERVER_URL}/api/announcement`)
    .then((r) => (r.ok ? r.json() : null))
    .then((d) => {
      if (!d) return;
      announcement = d.text || "";
      annUpdatedAt = d.updated_at || 0;
      // 广告：每条公告版本每个浏览器只自动弹一次（像“已打开的聊天窗”）：
      // 弹出即写 chat_ad_dismissed_at=当前 updated_at，刷新不再重复弹；
      // 后台更新公告（updated_at 变新）后，下次访问会再自动弹一次。
      // 之前 d036618 误加的“永久只弹一次”标志 chat_ad_dismissed 在这里迁移为“当前版本已弹过”。
      if (localStorage.getItem("chat_ad_dismissed") === "1") {
        localStorage.removeItem("chat_ad_dismissed");
        if (annUpdatedAt > adDismissedAt) {
          adDismissedAt = annUpdatedAt;
          localStorage.setItem("chat_ad_dismissed_at", String(adDismissedAt));
        }
      }
      if (announcement && annUpdatedAt > adDismissedAt) {
        annClosed = false;
        dismissAnnouncementAd();
        toggleOpen(true);
        return;
      }
      updateAnnouncementUI();
    })
    .catch(() => {});

  // 挂载到页面
  const mount = () => {
    document.body.appendChild(host);
    renderView();
  };
  if (document.body) {
    mount();
  } else {
    document.addEventListener("DOMContentLoaded", mount, { once: true });
  }
})();