/* ===========================================================
   直播监控 · 前端逻辑
   原生 JS，无任何框架与外部依赖。
   页面切换使用 History API（/ 与 /settings）。
   =========================================================== */
(function () {
  'use strict';

  // ---------------- 基础工具 ----------------

  var PLATFORM_NAMES = { bilibili: 'B站', douyin: '抖音', huya: '虎牙', douyu: '斗鱼' };

  function $(sel, root) { return (root || document).querySelector(sel); }
  function $all(sel, root) { return Array.prototype.slice.call((root || document).querySelectorAll(sel)); }

  // 统一请求封装：401 时跳回登录页
  function api(path, opts) {
    opts = opts || {};
    opts.credentials = 'same-origin';
    opts.headers = Object.assign({ 'Content-Type': 'application/json' }, opts.headers || {});
    return fetch(path, opts).then(function (r) {
      return r.json().catch(function () { return {}; }).then(function (body) {
        if (r.status === 401) {
          location.replace('/login?next=' + encodeURIComponent(location.pathname));
          throw new Error('登录已过期');
        }
        if (!r.ok) {
          var msg = (body && body.error) || ('HTTP ' + r.status);
          var e = new Error(msg);
          e.body = body;
          throw e;
        }
        return body;
      });
    });
  }

  var toastBox = null;
  function toast(msg, kind) {
    if (!toastBox) {
      toastBox = document.getElementById('toasts');
    }
    var el = document.createElement('div');
    el.className = 'toast toast-' + (kind || 'info');
    var icon = kind === 'ok' ? '✓' : (kind === 'err' ? '✕' : 'ℹ');
    var ic = document.createElement('span');
    ic.className = 'toast-icon';
    ic.textContent = icon;
    var tx = document.createElement('span');
    tx.textContent = msg;
    el.appendChild(ic);
    el.appendChild(tx);
    toastBox.appendChild(el);
    setTimeout(function () {
      el.style.transition = 'opacity .25s, transform .25s';
      el.style.opacity = '0';
      el.style.transform = 'translateX(16px)';
      setTimeout(function () { el.remove(); }, 260);
    }, kind === 'err' ? 6000 : 3200);
  }

  function fmtTime(iso) {
    if (!iso) return '—';
    var d = new Date(iso);
    if (isNaN(d.getTime())) return iso;
    var p = function (n) { return (n < 10 ? '0' : '') + n; };
    return d.getFullYear() + '-' + p(d.getMonth() + 1) + '-' + p(d.getDate()) +
      ' ' + p(d.getHours()) + ':' + p(d.getMinutes()) + ':' + p(d.getSeconds());
  }

  function fmtDuration(ms) {
    if (ms == null || isNaN(ms) || ms < 0) return '';
    var s = Math.floor(ms / 1000);
    var h = Math.floor(s / 3600);
    var m = Math.floor(s / 60) % 60;
    var sec = s % 60;
    if (h > 0) return h + ':' + (m < 10 ? '0' : '') + m + ':' + (sec < 10 ? '0' : '') + sec;
    return (m < 10 ? '0' : '') + m + ':' + (sec < 10 ? '0' : '') + sec;
  }

  // 绝对时间 → 相对描述
  function relTime(iso) {
    if (!iso) return '';
    var d = new Date(iso).getTime();
    if (isNaN(d)) return '';
    var diff = Date.now() - d;
    if (diff < 0) diff = 0;
    var s = Math.floor(diff / 1000);
    if (s < 60) return s + ' 秒前';
    var m = Math.floor(s / 60);
    if (m < 60) return m + ' 分钟前';
    var h = Math.floor(m / 60);
    if (h < 24) return h + ' 小时前';
    return Math.floor(h / 24) + ' 天前';
  }

  // ---------------- 主题 ----------------

  function applyTheme(t) {
    document.documentElement.setAttribute('data-theme', t === 'light' ? 'light' : 'dark');
    try { localStorage.setItem('lm-theme', t); } catch (e) {}
  }
  (function initTheme() {
    var t = 'dark';
    try { t = localStorage.getItem('lm-theme') || 'dark'; } catch (e) {}
    applyTheme(t);
  })();
  var themeBtn = document.getElementById('theme-toggle');
  if (themeBtn) {
    themeBtn.addEventListener('click', function () {
      var cur = document.documentElement.getAttribute('data-theme');
      applyTheme(cur === 'light' ? 'dark' : 'light');
    });
  }

  // ---------------- 应用状态 ----------------

  var state = {
    rooms: [],
    settings: null,
    platformFilter: 'all',
    stateFilter: 'all',
    page: 'monitor',
    pickedOpenids: {},
    lastRoomState: {},   // roomId -> state，用于检测状态跳变、触发闪烁
    recentMessages: [],
    eventSource: null,
    sseOk: false
  };

  // ---------------- 路由 ----------------

  function route() {
    var path = location.pathname;
    if (path === '/settings') {
      state.page = 'settings';
      $('#view-monitor').hidden = true;
      $('#view-settings').hidden = false;
      setNav('settings');
      document.title = '设置 · 直播监控';
      loadSettingsPage();
    } else {
      state.page = 'monitor';
      $('#view-monitor').hidden = false;
      $('#view-settings').hidden = true;
      setNav('monitor');
      document.title = '直播监控';
      loadMonitor();
    }
  }
  function setNav(key) {
    $all('.nav a').forEach(function (a) {
      a.classList.toggle('active', a.getAttribute('data-nav') === key);
    });
  }
  // 拦截站内链接，避免整页刷新
  document.addEventListener('click', function (e) {
    var a = e.target.closest('a[href]');
    if (!a) return;
    var href = a.getAttribute('href');
    if (!href || href.charAt(0) !== '/') return;
    if (a.target === '_blank' || e.metaKey || e.ctrlKey || e.shiftKey || e.button !== 0) return;
    if (href === '/login') return;
    e.preventDefault();
    if (location.pathname !== href) {
      history.pushState({}, '', href);
      route();
    }
  });
  window.addEventListener('popstate', route);

  // ---------------- 登录 / 退出 ----------------

  document.getElementById('logout-btn').addEventListener('click', function () {
    fetch('/api/auth/logout', { method: 'POST', credentials: 'same-origin' })
      .finally(function () { location.replace('/login'); });
  });

  // ---------------- 全局配置（默认密码提示） ----------------

  api('/api/auth/me').then(function (me) {
    if (me && me.defaultPassword) {
      document.getElementById('default-pwd-banner').hidden = false;
    }
  }).catch(function () {});

  // ---------------- 监控页 ----------------

  function loadMonitor() {
    loadRooms();
    loadStats();
    loadChannelBadge();
  }

  function loadStats() {
    api('/api/status').then(function (s) {
      $('#stat-total').textContent = s.total_rooms;
      $('#stat-live').textContent = s.live_rooms;
      $('#stat-offline').textContent = Math.max(0, s.total_rooms - s.live_rooms - s.error_rooms);
      $('#stat-notices').textContent = s.today_notices;
      var sub = '共 ' + s.total_rooms + ' 个房间';
      if (s.error_rooms > 0) sub += '，' + s.error_rooms + ' 个检测异常';
      $('#monitor-sub').textContent = sub;
    }).catch(function (e) { toast('读取统计失败：' + e.message, 'err'); });
  }

  function loadRooms() {
    api('/api/rooms').then(function (res) {
      var prev = state.rooms;
      state.rooms = res.rooms || [];
      // 首次加载时不闪，之后按变化闪
      var prevMap = {};
      prev.forEach(function (r) { prevMap[r.id] = r.state; });
      state.rooms.forEach(function (r) {
        if (prevMap[r.id] !== undefined && prevMap[r.id] !== r.state && state.lastRoomState[r.id] !== undefined) {
          state.lastRoomState[r.id] = r.state;
          pendingFlash[r.id] = r.state;
        }
        state.lastRoomState[r.id] = r.state;
      });
      renderRooms();
      updateStatsFromRooms();
    }).catch(function (e) { toast('读取房间失败：' + e.message, 'err'); });
  }

  var pendingFlash = {};

  function updateStatsFromRooms() {
    var live = 0, err = 0;
    state.rooms.forEach(function (r) {
      if (r.state === 'live') live++;
      if (r.last_error) err++;
    });
    // 统计以 /api/status 为准，这里只做乐观更新
    if (state.rooms.length) {
      $('#stat-total').textContent = state.rooms.length;
      $('#stat-live').textContent = live;
      $('#stat-offline').textContent = Math.max(0, state.rooms.length - live - err);
      var sub = '共 ' + state.rooms.length + ' 个房间';
      if (err > 0) sub += '，' + err + ' 个检测异常';
      $('#monitor-sub').textContent = sub;
    }
  }

  function effectiveState(r) {
    if (r.last_error && r.state !== 'live') return 'error';
    if (r.state === 'live') return 'live';
    if (r.state === 'offline') return 'offline';
    return 'unknown';
  }

  function matchesFilter(r) {
    if (state.platformFilter !== 'all' && r.platform !== state.platformFilter) return false;
    if (state.stateFilter !== 'all') {
      var es = effectiveState(r);
      if (state.stateFilter === 'error') return es === 'error';
      if (state.stateFilter === 'live') return es === 'live';
      if (state.stateFilter === 'offline') return es === 'offline' || es === 'unknown';
    }
    return true;
  }

  function renderRooms() {
    var grid = $('#room-grid');
    var rooms = state.rooms.filter(matchesFilter);

    if (!state.rooms.length) {
      grid.innerHTML = '';
      var empty = document.createElement('div');
      empty.className = 'empty';
      empty.innerHTML = '<h3>还没有监控任何房间</h3><p>去设置页添加第一个直播间，添加后会自动检测一次</p>';
      var a = document.createElement('a');
      a.className = 'btn btn-primary';
      a.href = '/settings';
      a.textContent = '去添加房间';
      empty.appendChild(a);
      grid.appendChild(empty);
      return;
    }

    if (!rooms.length) {
      grid.innerHTML = '';
      var none = document.createElement('div');
      none.className = 'empty';
      none.innerHTML = '<h3>没有符合条件的房间</h3><p>试试切换平台或状态筛选</p>';
      grid.appendChild(none);
      return;
    }

    grid.innerHTML = '';
    rooms.forEach(function (r) {
      grid.appendChild(renderCard(r));
    });

    // 渲染后播放闪烁动画
    Object.keys(pendingFlash).forEach(function (id) {
      var el = grid.querySelector('.card[data-room-id="' + id + '"]');
      if (el) {
        var cls = pendingFlash[id] === 'live' ? 'flash-live' : 'flash-offline';
        el.classList.add(cls);
        setTimeout(function () { el.classList.remove(cls); }, 1700);
      }
    });
    pendingFlash = {};

    updateDurations();
  }

  function renderCard(r) {
    var es = effectiveState(r);
    var card = document.createElement('article');
    card.className = 'card' + (es === 'live' ? ' is-live' : '') + (es === 'error' ? ' is-error' : '');
    card.setAttribute('data-room-id', r.id);

    // ---- 顶部：平台徽标 + 名称/标题 ----
    var top = document.createElement('div');
    top.className = 'card-top';

    var badge = document.createElement('span');
    badge.className = 'pf-badge';
    badge.setAttribute('data-platform', r.platform);
    badge.textContent = PLATFORM_NAMES[r.platform] || r.platform;
    top.appendChild(badge);

    var head = document.createElement('div');
    head.className = 'card-head';
    var name = document.createElement('div');
    name.className = 'card-name';
    name.textContent = r.alias || r.anchor || ('房间 ' + r.room_id);
    name.title = name.textContent;
    head.appendChild(name);
    var title = document.createElement('div');
    title.className = 'card-title';
    title.textContent = r.title || (r.enabled ? '标题获取中…' : '已禁用');
    title.title = title.textContent;
    head.appendChild(title);
    top.appendChild(head);

    var dot = document.createElement('span');
    dot.className = 'dot dot-' + es;
    top.appendChild(dot);
    card.appendChild(top);

    // ---- 状态行 ----
    var meta = document.createElement('div');
    meta.className = 'card-meta-row';

    var stateText = document.createElement('span');
    stateText.className = 'state-text ' + es;
    if (es === 'live') stateText.textContent = r.live_label === '轮播' ? '轮播' : '直播中';
    else if (es === 'offline' && r.live_label === '受限') {
      // 房间被平台限制（私密/仅粉丝/审核中），不是我们的故障
      stateText.textContent = '受限';
      stateText.className = 'state-text restricted';
      stateText.title = '平台限制了该房间的访问（私密直播间 / 仅粉丝可见 / 审核中等），监控无法获取状态';
    }
    else if (es === 'offline') stateText.textContent = r.live_label === '轮播' ? '轮播' : '离线';
    else if (es === 'error') stateText.textContent = '检测异常';
    else stateText.textContent = '待检测';
    meta.appendChild(stateText);

    if (es === 'live' && r.live_since) {
      var dur = document.createElement('span');
      dur.className = 'duration';
      dur.setAttribute('data-since', r.live_since);
      // 平台给不出开播时间（如虎牙）时，live_since 实际是「首次探测到在播」的时间，
      // 显示成「已监测 xx」避免误以为是本场直播时长。
      if (!r.live_time) {
        dur.setAttribute('data-prefix', '已监测 ');
        dur.title = '该平台不返回开播时间，这里显示的是监控首次探测到在播的时长';
      }
      dur.textContent = (dur.getAttribute('data-prefix') || '') + fmtDuration(Date.now() - new Date(r.live_since).getTime());
      meta.appendChild(dur);
    }
    if (r.online) {
      var on = document.createElement('span');
      on.className = 'tag';
      on.textContent = '人气 ' + r.online;
      meta.appendChild(on);
    }
    if (!r.enabled) {
      var dis = document.createElement('span');
      dis.className = 'tag tag-warn';
      dis.textContent = '已禁用';
      meta.appendChild(dis);
    }
    if (r.last_checked) {
      var chk = document.createElement('span');
      chk.className = 'tag';
      chk.textContent = '检测 ' + relTime(r.last_checked);
      chk.title = fmtTime(r.last_checked);
      meta.appendChild(chk);
    }
    card.appendChild(meta);

    // ---- 错误信息 ----
    if (es === 'error' && r.last_error) {
      var errLine = document.createElement('div');
      errLine.className = 'event-error truncate-cell';
      errLine.textContent = r.last_error;
      errLine.title = r.last_error;
      card.appendChild(errLine);
    }

    // ---- 操作 ----
    var actions = document.createElement('div');
    actions.className = 'card-actions';

    var openBtn = document.createElement('a');
    openBtn.className = 'btn btn-ghost btn-sm';
    openBtn.href = r.link;
    openBtn.target = '_blank';
    openBtn.rel = 'noopener noreferrer';
    openBtn.textContent = '打开直播间';
    actions.appendChild(openBtn);

    var checkBtn = document.createElement('button');
    checkBtn.className = 'btn btn-primary btn-sm';
    checkBtn.type = 'button';
    checkBtn.textContent = '立即检测';
    checkBtn.addEventListener('click', function () {
      checkRoom(r.id, checkBtn);
    });
    actions.appendChild(checkBtn);

    card.appendChild(actions);
    return card;
  }

  // 每秒钟刷新在播时长
  function updateDurations() {
    $all('.duration[data-since]').forEach(function (el) {
      var since = new Date(el.getAttribute('data-since')).getTime();
      if (!isNaN(since)) el.textContent = (el.getAttribute('data-prefix') || '') + fmtDuration(Date.now() - since);
    });
  }
  setInterval(function () {
    if (state.page === 'monitor') updateDurations();
  }, 1000);

  function checkRoom(id, btn) {
    var oldText = btn.textContent;
    btn.disabled = true;
    btn.innerHTML = '<span class="spinner"></span> 检测中';
    api('/api/rooms/' + id + '/check', { method: 'POST' }).then(function (res) {
      if (!res.ok) {
        toast('检测失败：' + (res.error || '未知错误'), 'err');
      } else {
        var st = res.status || {};
        var label = st.is_live ? '直播中' : (st.live_label || '未开播');
        toast('检测完成：' + label + (st.title ? '｜' + st.title : ''), 'ok');
      }
      loadRooms();
      loadStats();
    }).catch(function (e) {
      toast('检测失败：' + e.message, 'err');
    }).finally(function () {
      btn.disabled = false;
      btn.textContent = oldText;
    });
  }

  // 筛选按钮
  $all('#platform-filter .chip').forEach(function (b) {
    b.addEventListener('click', function () {
      state.platformFilter = b.getAttribute('data-pf');
      $all('#platform-filter .chip').forEach(function (x) { x.classList.toggle('active', x === b); });
      renderRooms();
    });
  });
  $all('#state-filter .chip').forEach(function (b) {
    b.addEventListener('click', function () {
      state.stateFilter = b.getAttribute('data-state');
      $all('#state-filter .chip').forEach(function (x) { x.classList.toggle('active', x === b); });
      renderRooms();
    });
  });

  document.getElementById('refresh-btn').addEventListener('click', function () {
    loadRooms(); loadStats();
  });

  // ---------------- SSE ----------------

  function connectSSE() {
    if (state.eventSource) {
      try { state.eventSource.close(); } catch (e) {}
    }
    var es = new EventSource('/api/stream');
    state.eventSource = es;

    es.addEventListener('hello', function () {
      state.sseOk = true;
      setSSEState(true);
    });
    es.addEventListener('rooms', function (ev) {
      try {
        var data = JSON.parse(ev.data);
        applyRoomsFromServer(data.rooms || []);
      } catch (e) {}
    });
    es.addEventListener('room', function (ev) {
      try {
        var room = JSON.parse(ev.data);
        applySingleRoom(room);
      } catch (e) {}
    });
    es.addEventListener('event', function (ev) {
      try {
        var d = JSON.parse(ev.data);
        if (d.type === 'live' || d.type === 'offline') {
          if (d.notified) toast(d.type === 'live' ? '检测到开播，已发送通知' : '检测到下播，已发送通知', 'ok');
          loadStats();
        }
      } catch (e) {}
    });
    es.onerror = function () {
      state.sseOk = false;
      setSSEState(false);
      // EventSource 会自己重连；若被服务端关闭（如登录过期）则不会，做一次兜底提示
    };
  }

  function setSSEState(ok) {
    var el = document.getElementById('sse-state');
    if (!el) return;
    el.textContent = ok ? '● 实时' : '○ 断开';
    el.style.color = ok ? 'var(--ok)' : 'var(--warn)';
    el.title = ok ? 'SSE 已连接，状态变更会实时推送' : 'SSE 连接断开，正在重连…';
  }

  function applyRoomsFromServer(rooms) {
    var prevMap = {};
    state.rooms.forEach(function (r) { prevMap[r.id] = r; });
    rooms.forEach(function (r) {
      var old = prevMap[r.id];
      if (old && old.state !== r.state) {
        pendingFlash[r.id] = r.state;
      }
    });
    // 首次加载（之前没有数据）不算闪烁
    if (!state.rooms.length) pendingFlash = {};
    state.rooms = rooms;
    if (state.page === 'monitor') renderRooms();
    updateStatsFromRooms();
    if (!state.rooms.length) loadStats();
  }

  function applySingleRoom(room) {
    if (!room) return;
    var found = false;
    for (var i = 0; i < state.rooms.length; i++) {
      if (state.rooms[i].id === room.id) {
        if (state.rooms[i].state !== room.state) pendingFlash[room.id] = room.state;
        state.rooms[i] = room;
        found = true;
        break;
      }
    }
    if (!found) {
      // 新房间：重新拉全量
      loadRooms();
      return;
    }
    if (state.page === 'monitor') renderRooms();
    updateStatsFromRooms();
  }

  // ---------------- 设置页 ----------------

  function loadSettingsPage() {
    loadRoomsForSettings();
    loadSettings();
    loadEvents();
    loadRecentMessages();
    loadClawbot();
    var cb = location.origin + '/api/qq/callback';
    document.getElementById('callback-url').textContent = cb;
  }

  function loadRoomsForSettings() {
    api('/api/rooms').then(function (res) {
      state.rooms = res.rooms || [];
      renderRoomsTable();
    }).catch(function (e) { toast('读取房间失败：' + e.message, 'err'); });
  }

  function renderRoomsTable() {
    var tbody = document.getElementById('rooms-tbody');
    if (!state.rooms.length) {
      tbody.innerHTML = '';
      var tr = document.createElement('tr');
      var td = document.createElement('td');
      td.colSpan = 7;
      td.className = 'muted';
      td.style.textAlign = 'center';
      td.style.padding = '28px';
      td.textContent = '还没有房间，点右上角「+ 新增房间」添加';
      tr.appendChild(td);
      tbody.appendChild(tr);
      return;
    }

    tbody.innerHTML = '';
    state.rooms.forEach(function (r) {
      var tr = document.createElement('tr');

      var tdPf = document.createElement('td');
      var badge = document.createElement('span');
      badge.className = 'pf-badge';
      badge.setAttribute('data-platform', r.platform);
      badge.textContent = PLATFORM_NAMES[r.platform] || r.platform;
      tdPf.appendChild(badge);
      tr.appendChild(tdPf);

      var tdRid = document.createElement('td');
      tdRid.className = 'mono';
      tdRid.textContent = r.room_id;
      tr.appendChild(tdRid);

      var tdAlias = document.createElement('td');
      var aliasInput = document.createElement('input');
      aliasInput.className = 'input';
      aliasInput.style.height = '30px';
      aliasInput.style.fontSize = '12.5px';
      aliasInput.style.minWidth = '110px';
      aliasInput.value = r.alias || '';
      aliasInput.placeholder = '别名（可选）';
      aliasInput.addEventListener('change', function () {
        updateRoom(r.id, { alias: aliasInput.value }, aliasInput);
      });
      tdAlias.appendChild(aliasInput);
      tr.appendChild(tdAlias);

      var tdInfo = document.createElement('td');
      tdInfo.className = 'truncate-cell';
      var strong = document.createElement('div');
      strong.textContent = r.anchor || '—';
      strong.style.fontWeight = '600';
      tdInfo.appendChild(strong);
      var ttl = document.createElement('div');
      ttl.className = 'muted';
      ttl.style.fontSize = '12px';
      ttl.textContent = r.title || '—';
      ttl.title = r.title || '';
      tdInfo.appendChild(ttl);
      tr.appendChild(tdInfo);

      var tdState = document.createElement('td');
      tdState.className = 'nowrap';
      var es = effectiveState(r);
      var sb = document.createElement('span');
      sb.className = 'badge ' + (es === 'live' ? 'badge-fail' : (es === 'error' ? 'badge-warn' : 'badge-neutral'));
      sb.textContent = es === 'live' ? '直播中' : (es === 'error' ? '检测异常' : (es === 'offline' ? '离线' : '待检测'));
      tdState.appendChild(sb);
      tr.appendChild(tdState);

      var tdEnabled = document.createElement('td');
      var lbl = document.createElement('label');
      lbl.className = 'checkbox';
      var cb = document.createElement('input');
      cb.type = 'checkbox';
      cb.checked = !!r.enabled;
      cb.addEventListener('change', function () {
        updateRoom(r.id, { enabled: cb.checked }, cb);
      });
      lbl.appendChild(cb);
      tdEnabled.appendChild(lbl);
      tr.appendChild(tdEnabled);

      var tdActions = document.createElement('td');
      tdActions.className = 'actions';

      var checkBtn = document.createElement('button');
      checkBtn.className = 'btn btn-ghost btn-sm';
      checkBtn.type = 'button';
      checkBtn.textContent = '立即检测';
      checkBtn.addEventListener('click', function () {
        checkRoomInSettings(r.id, checkBtn, tr);
      });
      tdActions.appendChild(checkBtn);

      var delBtn = document.createElement('button');
      delBtn.className = 'btn btn-danger btn-sm';
      delBtn.type = 'button';
      delBtn.textContent = '删除';
      delBtn.addEventListener('click', function () {
        if (!confirm('确定删除这个房间吗？\n' + (r.alias || r.anchor || r.room_id))) return;
        api('/api/rooms/' + r.id, { method: 'DELETE' }).then(function () {
          toast('已删除', 'ok');
          loadRoomsForSettings();
        }).catch(function (e) { toast('删除失败：' + e.message, 'err'); });
      });
      tdActions.appendChild(delBtn);
      tr.appendChild(tdActions);

      tbody.appendChild(tr);
    });
  }

  // 设置页里的「立即检测」：直接在行下方展示解析结果
  function checkRoomInSettings(id, btn, tr) {
    btn.disabled = true;
    btn.innerHTML = '<span class="spinner"></span>';
    api('/api/rooms/' + id + '/check', { method: 'POST' }).then(function (res) {
      var detail = document.createElement('tr');
      detail.className = 'check-detail';
      var td = document.createElement('td');
      td.colSpan = 7;
      td.style.background = 'var(--bg-elev-2)';
      var pre = document.createElement('pre');
      pre.className = 'code';
      if (!res.ok) {
        pre.textContent = '检测失败：' + (res.error || '未知错误');
      } else {
        var st = res.status || {};
        var lines = [
          '平台状态：' + (st.is_live ? '直播中' : (st.live_label || '未开播')),
          '标题：' + (st.title || '（空）'),
          '主播：' + (st.anchor || '（空）'),
          '开播时间：' + (st.live_time || '（空）'),
          '人气：' + (st.online || '（空）'),
          '本次触发通知：' + (res.notified ? '是' : '否')
        ];
        if (st.raw && typeof st.raw === 'object') {
          try { lines.push('\n原始 JSON（截断）：\n' + JSON.stringify(st.raw).slice(0, 1200)); } catch (e) {}
        }
        pre.textContent = lines.join('\n');
      }
      td.appendChild(pre);
      detail.appendChild(td);
      // 移除已有的详情行
      var next = tr.nextElementSibling;
      if (next && next.classList.contains('check-detail')) next.remove();
      tr.parentNode.insertBefore(detail, tr.nextSibling);
      setTimeout(function () { detail.remove(); }, 15000);
    }).catch(function (e) {
      toast('检测失败：' + e.message, 'err');
    }).finally(function () {
      btn.disabled = false;
      btn.textContent = '立即检测';
      loadRoomsForSettings();
    });
  }

  function updateRoom(id, patch, control) {
    if (control) control.disabled = true;
    api('/api/rooms/' + id, { method: 'PUT', body: JSON.stringify(patch) }).then(function () {
      toast('已保存', 'ok');
    }).catch(function (e) {
      toast('保存失败：' + e.message, 'err');
    }).finally(function () {
      if (control) control.disabled = false;
      loadRoomsForSettings();
    });
  }

  // ---- 新增房间弹窗 ----

  var modal = document.getElementById('room-modal');
  function openModal() {
    modal.hidden = false;
    document.body.style.overflow = 'hidden'; // 锁背景滚动，避免双滚动条
    document.getElementById('room-modal-error').hidden = true;
    document.getElementById('new-room-id').value = '';
    document.getElementById('new-alias').value = '';
    setTimeout(function () { document.getElementById('new-room-id').focus(); }, 50);
  }
  function closeModal() { modal.hidden = true; document.body.style.overflow = ''; }

  document.getElementById('add-room-btn').addEventListener('click', openModal);
  document.getElementById('room-modal-close').addEventListener('click', closeModal);
  document.getElementById('room-modal-cancel').addEventListener('click', closeModal);
  modal.addEventListener('click', function (e) { if (e.target === modal) closeModal(); });
  document.addEventListener('keydown', function (e) {
    if (e.key === 'Escape' && !modal.hidden) closeModal();
  });

  document.getElementById('room-modal-submit').addEventListener('click', function () {
    var btn = this;
    var errEl = document.getElementById('room-modal-error');
    var platform = document.getElementById('new-platform').value;
    var roomId = document.getElementById('new-room-id').value.trim();
    var alias = document.getElementById('new-alias').value.trim();
    if (!roomId) {
      errEl.textContent = '请输入房间号';
      errEl.hidden = false;
      return;
    }
    errEl.hidden = true;
    btn.disabled = true;
    btn.innerHTML = '<span class="spinner"></span> 添加并检测中…';
    api('/api/rooms', {
      method: 'POST',
      body: JSON.stringify({ platform: platform, room_id: roomId, alias: alias })
    }).then(function (room) {
      toast('已添加：' + (room.alias || room.anchor || room.room_id), 'ok');
      closeModal();
      loadRoomsForSettings();
      if (state.page === 'monitor') loadRooms();
    }).catch(function (e) {
      errEl.textContent = e.message;
      errEl.hidden = false;
    }).finally(function () {
      btn.disabled = false;
      btn.textContent = '添加并检测';
    });
  });

  // ---- 设置读写 ----

  function loadSettings() {
    api('/api/settings').then(function (s) {
      state.settings = s;
      document.getElementById('poll-interval').value = s.poll_interval;
      renderChannelChecks(s.notify_channels || []);
      renderChannelBadge(s.notify_channels || []);
      document.getElementById('qq-app-id').value = s.qq_app_id || '';
      document.getElementById('qq-app-secret').value = '';
      document.getElementById('qq-app-secret').placeholder = s.qq_has_secret ? '已配置，留空不修改' : '未配置，请填写';
      document.getElementById('qq-app-secret-hint').textContent = s.qq_has_secret ? '已配置（不回显明文）' : '未配置';
      document.getElementById('webhook-url').value = s.webhook_url || '';
      document.getElementById('webhook-secret').value = '';
      document.getElementById('webhook-secret').placeholder = s.webhook_has_secret ? '已配置，留空不修改' : '可选';
      document.getElementById('webhook-secret-hint').textContent = s.webhook_has_secret ? '已配置（不回显明文）' : '未配置';
      document.getElementById('notify-offline').checked = !!s.notify_on_offline;
      document.getElementById('qq-sandbox').checked = !!s.qq_sandbox;
      renderTargets(s.qq_targets || []);
    }).catch(function (e) { toast('读取设置失败：' + e.message, 'err'); });
  }

  function renderTargets(targets) {
    var box = document.getElementById('qq-targets');
    box.innerHTML = '';
    if (!targets.length) {
      var hint = document.createElement('p');
      hint.className = 'field-hint';
      hint.style.margin = '0 0 9px';
      hint.textContent = '还没有接收目标，至少添加一个才能收到通知。';
      box.appendChild(hint);
    }
    targets.forEach(function (t) { box.appendChild(targetRow(t)); });
  }

  function targetRow(t) {
    t = t || { type: 'user', openid: '', note: '' };
    var row = document.createElement('div');
    row.className = 'target-row';

    var sel = document.createElement('select');
    sel.className = 'select';
    [['user', '私聊'], ['group', '群聊']].forEach(function (opt) {
      var o = document.createElement('option');
      o.value = opt[0];
      o.textContent = opt[1];
      if (t.type === opt[0]) o.selected = true;
      sel.appendChild(o);
    });
    row.appendChild(sel);

    var oid = document.createElement('input');
    oid.className = 'input';
    oid.type = 'text';
    oid.placeholder = 'openid' + (t.type === 'group' ? '（群）' : '（用户）');
    oid.value = t.openid || '';
    row.appendChild(oid);

    var note = document.createElement('input');
    note.className = 'input note';
    note.type = 'text';
    note.placeholder = '备注';
    note.value = t.note || '';
    row.appendChild(note);

    var del = document.createElement('button');
    del.className = 'btn btn-danger btn-sm';
    del.type = 'button';
    del.textContent = '✕';
    del.title = '删除该目标';
    del.addEventListener('click', function () { row.remove(); });
    row.appendChild(del);

    return row;
  }

  document.getElementById('add-target-btn').addEventListener('click', function () {
    document.getElementById('qq-targets').appendChild(targetRow({ type: 'user', openid: '', note: '' }));
  });

  function collectTargets() {
    return $all('#qq-targets .target-row').map(function (row) {
      return {
        type: row.querySelector('select').value,
        openid: row.querySelectorAll('input')[0].value.trim(),
        note: row.querySelectorAll('input')[1].value.trim()
      };
    }).filter(function (t) { return t.openid; });
  }

  function saveSettings(payload, btn) {
    if (btn) { btn.disabled = true; }
    return api('/api/settings', { method: 'PUT', body: JSON.stringify(payload) })
      .then(function (s) {
        state.settings = s;
        toast('设置已保存', 'ok');
        return s;
      })
      .catch(function (e) { toast('保存失败：' + e.message, 'err'); throw e; })
      .finally(function () { if (btn) btn.disabled = false; });
  }

  document.getElementById('save-poll-btn').addEventListener('click', function () {
    var v = parseInt(document.getElementById('poll-interval').value, 10);
    if (!v || v < 30 || v > 600) { toast('轮询间隔必须在 30~600 秒之间', 'err'); return; }
    saveSettings({ poll_interval: v }, this).then(loadSettings).catch(function () {});
  });

  document.getElementById('save-notify-btn').addEventListener('click', function () {
    var payload = {
      qq_app_id: document.getElementById('qq-app-id').value.trim(),
      qq_targets: collectTargets(),
      webhook_url: document.getElementById('webhook-url').value.trim(),
      notify_on_offline: document.getElementById('notify-offline').checked,
      qq_sandbox: document.getElementById('qq-sandbox').checked
    };
    var secret = document.getElementById('qq-app-secret').value.trim();
    if (secret) payload.qq_app_secret = secret;
    var whSecret = document.getElementById('webhook-secret').value.trim();
    if (whSecret) payload.webhook_secret = whSecret;

    saveSettings(payload, this).then(loadSettings).catch(function () {});
  });

  // ---- 测试通知 ----

  document.getElementById('test-notify-btn').addEventListener('click', function () {
    var btn = this;
    btn.disabled = true;
    btn.innerHTML = '<span class="spinner"></span> 发送中…';
    var box = document.getElementById('test-result');
    box.innerHTML = '';

    api('/api/settings/test-notify', { method: 'POST', body: JSON.stringify({ channel: 'all' }) })
      .then(function (res) {
        renderTestResult(box, res);
        if (res.ok) toast('测试通知发送成功', 'ok');
        else toast('测试通知发送失败，详情见下方', 'err');
      })
      .catch(function (e) { toast('发送失败：' + e.message, 'err'); })
      .finally(function () {
        btn.disabled = false;
        btn.textContent = '发送测试通知';
        loadEvents();
      });
  });

  function renderTestResult(box, res) {
    (res.channels || []).forEach(function (ch) {
      var wrap = document.createElement('div');
      wrap.style.marginBottom = '12px';

      var head = document.createElement('div');
      head.style.display = 'flex';
      head.style.alignItems = 'center';
      head.style.gap = '8px';
      head.style.marginBottom = '6px';

      var title = document.createElement('strong');
      var channelNames = { wechat: '微信 ClawBot', qq: 'QQ Bot', webhook: 'Webhook', all: '全部渠道' };
      title.textContent = channelNames[ch.channel] || ch.channel;
      head.appendChild(title);

      var badge = document.createElement('span');
      if (!ch.enabled) {
        badge.className = 'badge badge-neutral';
        badge.textContent = '未配置';
      } else {
        var ok = (ch.results || []).some(function (r) { return r.success; });
        badge.className = 'badge ' + (ok ? 'badge-ok' : 'badge-fail');
        badge.textContent = ok ? '成功' : '失败';
      }
      head.appendChild(badge);
      wrap.appendChild(head);

      if (ch.error) {
        var e = document.createElement('div');
        e.className = 'event-error';
        e.textContent = ch.error;
        wrap.appendChild(e);
      }

      (ch.results || []).forEach(function (r) {
        var line = document.createElement('div');
        line.className = 'event-sub';
        line.textContent = '目标 ' + r.target + '：' + (r.success ? '成功' : '失败') +
          '（尝试 ' + r.attempts + ' 次）' + (r.error ? ' — ' + r.error : '');
        wrap.appendChild(line);

        if (r.response) {
          var pre = document.createElement('pre');
          pre.className = 'code';
          pre.style.marginTop = '6px';
          pre.textContent = prettyJSON(r.response);
          wrap.appendChild(pre);
        }
      });

      box.appendChild(wrap);
    });

    if (!(res.channels || []).length) {
      var p = document.createElement('p');
      p.className = 'field-hint';
      p.textContent = '没有可用的通知渠道，请先绑定微信 ClawBot，或配置 QQ Bot / Webhook。';
      box.appendChild(p);
    }
  }

  function prettyJSON(s) {
    try {
      var v = typeof s === 'string' ? JSON.parse(s) : s;
      return JSON.stringify(v, null, 2);
    } catch (e) {
      return String(s);
    }
  }

  // ---- 通知历史 ----

  document.getElementById('reload-events-btn').addEventListener('click', loadEvents);

  function loadEvents() {
    api('/api/events?limit=100').then(function (res) {
      renderEvents(res.events || []);
    }).catch(function (e) { toast('读取通知历史失败：' + e.message, 'err'); });
  }

  function renderEvents(events) {
    var box = document.getElementById('event-list');
    box.innerHTML = '';
    if (!events.length) {
      var p = document.createElement('div');
      p.className = 'event-item muted';
      p.textContent = '暂无通知记录';
      box.appendChild(p);
      return;
    }
    events.forEach(function (e) {
      var item = document.createElement('div');
      item.className = 'event-item';

      var time = document.createElement('div');
      time.className = 'event-time';
      time.textContent = fmtTime(e.created_at);
      item.appendChild(time);

      var main = document.createElement('div');
      main.className = 'event-main';

      var line1 = document.createElement('div');
      line1.className = 'event-line1';

      var typeBadge = document.createElement('span');
      var typeMap = { live: ['badge-fail', '开播'], offline: ['badge-neutral', '下播'], test: ['badge-info', '测试'] };
      var tm = typeMap[e.type] || ['badge-info', e.type];
      typeBadge.className = 'badge ' + tm[0];
      typeBadge.textContent = tm[1];
      line1.appendChild(typeBadge);

      if (e.room_name) {
        var room = document.createElement('span');
        room.className = 'event-room';
        room.textContent = e.room_name;
        line1.appendChild(room);
      }

      var chBadge = document.createElement('span');
      chBadge.className = 'badge badge-neutral';
      chBadge.textContent = ({ wechat: '微信', qq: 'QQ', webhook: 'Webhook' })[e.channel] || e.channel || '—';
      line1.appendChild(chBadge);

      var okBadge = document.createElement('span');
      okBadge.className = 'badge ' + (e.success ? 'badge-ok' : 'badge-fail');
      okBadge.textContent = e.success ? '成功' : '失败';
      line1.appendChild(okBadge);

      main.appendChild(line1);

      var sub = document.createElement('div');
      sub.className = 'event-sub';
      sub.textContent = '目标 ' + (e.target || '—') + ' · 尝试 ' + e.attempts + ' 次';
      main.appendChild(sub);

      if (e.error) {
        var err = document.createElement('div');
        err.className = 'event-error';
        err.textContent = e.error;
        main.appendChild(err);
      }

      item.appendChild(main);

      var actions = document.createElement('div');
      var detailBtn = document.createElement('button');
      detailBtn.className = 'btn-link';
      detailBtn.type = 'button';
      detailBtn.textContent = '详情';
      detailBtn.addEventListener('click', function () {
        var existing = item.querySelector('pre');
        if (existing) { existing.remove(); return; }
        var pre = document.createElement('pre');
        pre.className = 'code';
        pre.style.marginTop = '8px';
        pre.style.gridColumn = '1 / -1';
        pre.textContent = '【发送内容】\n' + (e.content || '') +
          '\n\n【平台响应】\n' + (e.response ? prettyJSON(e.response) : '（空）');
        main.appendChild(pre);
      });
      actions.appendChild(detailBtn);
      item.appendChild(actions);

      box.appendChild(item);
    });
  }

  // ---- 最近消息（提取 openid） ----

  document.getElementById('reload-msgs-btn').addEventListener('click', loadRecentMessages);

  function loadRecentMessages() {
    api('/api/settings/qq-recent-messages').then(function (res) {
      state.recentMessages = res.messages || [];
      renderRecentMessages();
    }).catch(function (e) { toast('读取消息失败：' + e.message, 'err'); });
  }

  function renderRecentMessages() {
    var box = document.getElementById('recent-msgs');
    box.innerHTML = '';
    if (!state.recentMessages.length) {
      var p = document.createElement('p');
      p.className = 'field-hint';
      p.textContent = '暂无消息。配置回调地址后，让用户私聊机器人发一条消息即可。';
      box.appendChild(p);
      return;
    }
    state.recentMessages.forEach(function (m) {
      var row = document.createElement('div');
      row.className = 'target-row';

      var info = document.createElement('div');
      info.style.flex = '1';
      info.style.minWidth = '0';

      var l1 = document.createElement('div');
      l1.style.fontSize = '12.5px';
      l1.style.fontWeight = '600';
      l1.textContent = (m.nickname || '未知用户') + ' · ' + (m.type === 'group' ? '群聊' : '私聊');
      info.appendChild(l1);

      var l2 = document.createElement('div');
      l2.className = 'mono';
      l2.style.color = 'var(--text-faint)';
      l2.style.fontSize = '11.5px';
      l2.style.wordBreak = 'break-all';
      l2.textContent = m.openid;
      info.appendChild(l2);

      row.appendChild(info);

      var useBtn = document.createElement('button');
      useBtn.className = 'btn btn-ghost btn-sm';
      useBtn.type = 'button';
      useBtn.textContent = '用作接收目标';
      useBtn.addEventListener('click', function () {
        var box2 = document.getElementById('qq-targets');
        var placeholder = box2.querySelector('.field-hint');
        if (placeholder) placeholder.remove();
        box2.appendChild(targetRow({ type: m.type, openid: m.openid, note: m.nickname }));
        toast('已添加到接收目标，记得点「保存通知设置」', 'ok');
      });
      row.appendChild(useBtn);

      box.appendChild(row);
    });
  }

  // ===========================================================
  // 微信 ClawBot（1.1.0）
  // ===========================================================

  var CHANNEL_LABELS = { wechat: '微信推送', qq: 'QQ 推送', webhook: 'Webhook 推送' };

  var claw = {
    status: null,
    contacts: [],
    targets: [],
    loginSession: null,
    pollTimer: null,
    countdownTimer: null
  };

  // ---- 监控页右上角的渠道标识 ----
  function loadChannelBadge() {
    api('/api/settings').then(function (s) {
      renderChannelBadge(s.notify_channels || []);
    }).catch(function () {
      var el = document.getElementById('channel-badge');
      if (el) el.classList.add('is-off');
    });
  }

  function renderChannelBadge(channels) {
    var el = document.getElementById('channel-badge');
    var text = document.getElementById('channel-badge-text');
    if (!el || !text) return;
    var names = channels.map(function (c) { return CHANNEL_LABELS[c] || c; });
    if (!names.length) {
      el.classList.add('is-off');
      text.textContent = '未启用通知';
      return;
    }
    el.classList.remove('is-off');
    text.textContent = names.join(' + ');
    el.title = '当前生效的通知渠道：' + names.join('、');
  }

  // ---- 状态加载 ----
  function loadClawbot() {
    return api('/api/clawbot/status').then(function (st) {
      claw.status = st;
      renderClawbot();
      if (st.logged_in) loadClawbotContacts();
      return st;
    }).catch(function (e) {
      toast('读取微信 ClawBot 状态失败：' + e.message, 'err');
    });
  }

  function renderClawbot() {
    var st = claw.status || {};
    var loggedIn = !!st.logged_in;

    document.getElementById('clawbot-logged-out').hidden = loggedIn;
    document.getElementById('clawbot-logged-in').hidden = !loggedIn;

    var badge = document.getElementById('clawbot-state-badge');
    if (loggedIn) {
      badge.className = 'badge badge-ok';
      badge.textContent = '已绑定';
    } else {
      badge.className = 'badge badge-neutral';
      badge.textContent = '未绑定';
    }
    if (!loggedIn) return;

    document.getElementById('clawbot-account').textContent = st.account_id || '—';
    document.getElementById('clawbot-base-url').textContent = st.base_url || '—';
    document.getElementById('clawbot-token-state').textContent = st.has_token ? '已保存（不回显）' : '缺失，请重新绑定';

    var mon = document.getElementById('clawbot-monitor');
    if (st.monitor_running) {
      var when = st.monitor_last_event_at ? '，最近活动 ' + relTime(st.monitor_last_event_at) : '';
      mon.innerHTML = '';
      var d = document.createElement('span');
      d.className = 'badge badge-ok';
      d.textContent = '监听中';
      mon.appendChild(d);
      mon.appendChild(document.createTextNode(when));
    } else {
      mon.innerHTML = '';
      var off = document.createElement('span');
      off.className = 'badge badge-warn';
      off.textContent = '未运行';
      mon.appendChild(off);
    }
    if (st.monitor_error) {
      var errLine = document.createElement('div');
      errLine.className = 'event-error';
      errLine.style.marginTop = '4px';
      errLine.textContent = st.monitor_error;
      mon.appendChild(errLine);
    }

    // 已经是「有推送目标」时，把「去微信发消息」的引导收起来
    var next = document.getElementById('clawbot-nextstep');
    if (next) next.hidden = (st.targets || []).length > 0;

    claw.targets = st.targets || [];
    renderClawbotTargets();
  }

  // ---- 最近联系人 ----
  function loadClawbotContacts() {
    return api('/api/clawbot/contacts?limit=20').then(function (res) {
      claw.contacts = res.contacts || [];
      renderClawbotContacts();
    }).catch(function (e) {
      // 未绑定时这个接口也可能返回 401/503，不打扰用户
      if (e.message && e.message.indexOf('登录') < 0) {
        toast('读取微信联系人失败：' + e.message, 'err');
      }
    });
  }

  function renderClawbotContacts() {
    var box = document.getElementById('clawbot-contacts');
    if (!box) return;
    box.innerHTML = '';

    if (!claw.contacts.length) {
      var p = document.createElement('p');
      p.className = 'field-hint';
      p.style.margin = '0';
      p.textContent = '暂无会话。请在微信里进入 设置 → 插件 → ClawBot，给这个 Bot 发一条消息，然后点右上角「↻ 刷新」。';
      box.appendChild(p);
      return;
    }

    claw.contacts.forEach(function (c) {
      var row = document.createElement('div');
      row.className = 'clawbot-row';

      var main = document.createElement('div');
      main.className = 'clawbot-row-main';

      var name = document.createElement('div');
      name.className = 'clawbot-row-name';
      name.textContent = c.nickname || '微信用户';
      if (!c.has_context) {
        var warn = document.createElement('span');
        warn.className = 'badge badge-warn';
        warn.textContent = '缺会话凭据';
        warn.title = '还没有抓到 context_token，请让 TA 再给 Bot 发一条消息';
        name.appendChild(warn);
      }
      if (c.is_target) {
        var tg = document.createElement('span');
        tg.className = 'badge badge-info';
        tg.textContent = '已是目标';
        name.appendChild(tg);
      }
      main.appendChild(name);

      var text = document.createElement('div');
      text.className = 'clawbot-row-text';
      text.textContent = (c.last_text || '（无文本内容）') + (c.last_at ? ' · ' + relTime(c.last_at) : '');
      text.title = c.last_text || '';
      main.appendChild(text);

      var uid = document.createElement('div');
      uid.className = 'clawbot-row-id';
      uid.textContent = c.user_id;
      main.appendChild(uid);

      row.appendChild(main);

      if (!c.is_target) {
        var addBtn = document.createElement('button');
        addBtn.className = 'btn btn-ghost btn-sm';
        addBtn.type = 'button';
        addBtn.textContent = '加为推送目标';
        addBtn.disabled = !c.has_context;
        if (!c.has_context) addBtn.title = '缺少会话凭据，请让 TA 先给 Bot 发一条消息';
        addBtn.addEventListener('click', function () { addClawbotTarget(c.user_id, addBtn); });
        row.appendChild(addBtn);
      }

      box.appendChild(row);
    });
  }

  // ---- 推送目标 ----
  function renderClawbotTargets() {
    var box = document.getElementById('clawbot-targets');
    if (!box) return;
    box.innerHTML = '';

    if (!claw.targets.length) {
      var p = document.createElement('p');
      p.className = 'field-hint';
      p.style.margin = '0';
      p.textContent = '还没有推送目标。从上面的联系人里点「加为推送目标」，至少加一个才能收到微信通知。';
      box.appendChild(p);
      return;
    }

    claw.targets.forEach(function (t) {
      var row = document.createElement('div');
      row.className = 'clawbot-row';

      var main = document.createElement('div');
      main.className = 'clawbot-row-main';

      var name = document.createElement('div');
      name.className = 'clawbot-row-name';
      name.textContent = t.nickname || '微信用户';
      var badge = document.createElement('span');
      badge.className = 'badge ' + (t.enabled ? 'badge-ok' : 'badge-neutral');
      badge.textContent = t.enabled ? '启用' : '已停用';
      name.appendChild(badge);
      main.appendChild(name);

      var uid = document.createElement('div');
      uid.className = 'clawbot-row-id';
      uid.textContent = t.user_id;
      main.appendChild(uid);

      row.appendChild(main);

      var toggle = document.createElement('button');
      toggle.className = 'btn btn-ghost btn-sm';
      toggle.type = 'button';
      toggle.textContent = t.enabled ? '停用' : '启用';
      toggle.addEventListener('click', function () { toggleClawbotTarget(t, toggle); });
      row.appendChild(toggle);

      var del = document.createElement('button');
      del.className = 'btn btn-danger btn-sm';
      del.type = 'button';
      del.textContent = '删除';
      del.addEventListener('click', function () {
        if (!confirm('确定删除这个推送目标吗？\n' + (t.nickname || t.user_id))) return;
        del.disabled = true;
        api('/api/clawbot/targets/' + t.id, { method: 'DELETE' }).then(function () {
          toast('已删除推送目标', 'ok');
          loadClawbot();
        }).catch(function (e) { toast('删除失败：' + e.message, 'err'); })
          .finally(function () { del.disabled = false; });
      });
      row.appendChild(del);

      box.appendChild(row);
    });
  }

  function addClawbotTarget(userID, btn) {
    btn.disabled = true;
    btn.innerHTML = '<span class="spinner"></span> 添加中';
    api('/api/clawbot/targets', { method: 'POST', body: JSON.stringify({ user_id: userID }) })
      .then(function (res) {
        toast('已加为推送目标', 'ok');
        if (res && res.warning) toast(res.warning, 'info');
        loadClawbot();
      })
      .catch(function (e) { toast('添加失败：' + e.message, 'err'); })
      .finally(function () {
        btn.disabled = false;
        btn.textContent = '加为推送目标';
      });
  }

  function toggleClawbotTarget(t, btn) {
    btn.disabled = true;
    api('/api/clawbot/targets/' + t.id, {
      method: 'PUT',
      body: JSON.stringify({ enabled: !t.enabled })
    }).then(function () {
      loadClawbot();
    }).catch(function (e) { toast('保存失败：' + e.message, 'err'); })
      .finally(function () { btn.disabled = false; });
  }

  // ---- 扫码登录 ----
  var clawModal = document.getElementById('clawbot-modal');

  function openClawModal() {
    clawModal.hidden = false;
    document.body.style.overflow = 'hidden';
    startClawLogin();
  }

  function closeClawModal() {
    clawModal.hidden = true;
    document.body.style.overflow = '';
    stopClawLogin();
  }

  function stopClawLogin() {
    if (claw.pollTimer) { clearTimeout(claw.pollTimer); claw.pollTimer = null; }
    if (claw.countdownTimer) { clearInterval(claw.countdownTimer); claw.countdownTimer = null; }
    claw.loginSession = null;
  }

  function setQRStatus(text, cls) {
    var el = document.getElementById('clawbot-qr-status');
    el.className = 'qr-status' + (cls ? ' is-' + cls : '');
    el.textContent = text;
  }

  function startClawLogin() {
    stopClawLogin();
    var img = document.getElementById('clawbot-qr');
    var ph = document.getElementById('clawbot-qr-placeholder');
    var errEl = document.getElementById('clawbot-qr-error');
    img.hidden = true;
    ph.hidden = false;
    errEl.hidden = true;
    setQRStatus('正在获取二维码…');
    document.getElementById('clawbot-qr-countdown').textContent = '';

    api('/api/clawbot/login/start', { method: 'POST', body: '{}' }).then(function (res) {
      claw.loginSession = res;
      showQR(res.qr_png_base64);
      startCountdown(res.expires_at);
      setQRStatus('等待扫码…', 'ready');
      pollClawLogin();
    }).catch(function (e) {
      ph.hidden = true;
      setQRStatus('获取二维码失败', 'error');
      errEl.textContent = e.message;
      errEl.hidden = false;
    });
  }

  function showQR(base64) {
    if (!base64) return;
    var img = document.getElementById('clawbot-qr');
    var ph = document.getElementById('clawbot-qr-placeholder');
    img.src = 'data:image/png;base64,' + base64;
    img.hidden = false;
    ph.hidden = true;
  }

  function startCountdown(expiresAt) {
    if (claw.countdownTimer) clearInterval(claw.countdownTimer);
    var target = new Date(expiresAt).getTime();
    var el = document.getElementById('clawbot-qr-countdown');

    function tick() {
      var left = Math.max(0, target - Date.now());
      var s = Math.ceil(left / 1000);
      if (s <= 0) {
        el.textContent = '二维码已过期';
        return;
      }
      var mm = Math.floor(s / 60);
      var ss = s % 60;
      el.textContent = '二维码有效期剩余 ' + mm + ':' + (ss < 10 ? '0' : '') + ss;
    }
    tick();
    claw.countdownTimer = setInterval(tick, 1000);
  }

  function pollClawLogin() {
    if (!claw.loginSession) return;
    var sid = claw.loginSession.session_id;

    api('/api/clawbot/login/poll?session_id=' + encodeURIComponent(sid)).then(function (res) {
      if (!claw.loginSession) return;

      // 服务端可能刷新过二维码（原二维码过期）
      if (res.qr_png_base64 && res.qr_png_base64 !== claw.loginSession.qr_png_base64) {
        claw.loginSession.qr_png_base64 = res.qr_png_base64;
        showQR(res.qr_png_base64);
        setQRStatus('二维码已刷新，请重新扫码', 'ready');
      }

      if (res.status === 'waiting') {
        setQRStatus('等待扫码…', 'ready');
      } else if (res.status === 'scanned') {
        setQRStatus('已扫码，请在手机上确认登录', 'scanned');
      } else if (res.status === 'confirmed') {
        setQRStatus('✅ 绑定成功，正在进入下一步…', 'done');
        stopClawLogin();
        toast('微信 ClawBot 绑定成功', 'ok');
        setTimeout(function () {
          closeClawModal();
          loadClawbot();
          loadSettings();
        }, 900);
        return;
      } else if (res.status === 'expired') {
        setQRStatus('二维码已过期', 'error');
        var errEl = document.getElementById('clawbot-qr-error');
        errEl.textContent = res.error || '登录会话已过期，请点「刷新二维码」';
        errEl.hidden = false;
        stopClawLogin();
        return;
      }
      // 继续轮询（2 秒一次，服务端只读快照，不会挂住）
      claw.pollTimer = setTimeout(pollClawLogin, 2000);
    }).catch(function (e) {
      setQRStatus('轮询失败：' + e.message, 'error');
      if (claw.loginSession) claw.pollTimer = setTimeout(pollClawLogin, 4000);
    });
  }

  document.getElementById('clawbot-login-btn').addEventListener('click', openClawModal);
  document.getElementById('clawbot-modal-close').addEventListener('click', closeClawModal);
  document.getElementById('clawbot-modal-cancel').addEventListener('click', closeClawModal);
  document.getElementById('clawbot-qr-refresh').addEventListener('click', startClawLogin);
  clawModal.addEventListener('click', function (e) { if (e.target === clawModal) closeClawModal(); });
  document.addEventListener('keydown', function (e) {
    if (e.key === 'Escape' && !clawModal.hidden) closeClawModal();
  });

  document.getElementById('clawbot-reload-contacts').addEventListener('click', function () {
    loadClawbotContacts();
    loadClawbot();
  });

  // ---- 解绑 ----
  document.getElementById('clawbot-logout-btn').addEventListener('click', function () {
    if (!confirm('确定解绑微信吗？\n解绑后会停止消息监听，并清空联系人与推送目标。')) return;
    var btn = this;
    btn.disabled = true;
    api('/api/clawbot/logout', { method: 'POST', body: '{}' }).then(function () {
      toast('已解绑微信 ClawBot', 'ok');
      claw.contacts = [];
      claw.targets = [];
      loadClawbot();
    }).catch(function (e) {
      toast('解绑失败：' + e.message, 'err');
    }).finally(function () { btn.disabled = false; });
  });

  // ---- 微信测试通知 ----
  document.getElementById('clawbot-test-btn').addEventListener('click', function () {
    var btn = this;
    btn.disabled = true;
    btn.innerHTML = '<span class="spinner"></span> 发送中…';
    var box = document.getElementById('clawbot-test-result');
    box.innerHTML = '';

    api('/api/settings/test-notify', { method: 'POST', body: JSON.stringify({ channel: 'wechat' }) })
      .then(function (res) {
        renderTestResult(box, res);
        if (res.ok) toast('微信测试通知发送成功', 'ok');
        else toast('微信测试通知发送失败，详情见下方', 'err');
      })
      .catch(function (e) { toast('发送失败：' + e.message, 'err'); })
      .finally(function () {
        btn.disabled = false;
        btn.textContent = '发送测试通知（微信）';
        loadEvents();
      });
  });

  // ---- 渠道勾选保存 ----
  document.getElementById('save-channels-btn').addEventListener('click', function () {
    var picked = [];
    if (document.getElementById('ch-wechat').checked) picked.push('wechat');
    if (document.getElementById('ch-qq').checked) picked.push('qq');
    if (document.getElementById('ch-webhook').checked) picked.push('webhook');
    if (!picked.length) {
      toast('至少要勾选一个通知渠道（推荐微信 ClawBot）', 'err');
      return;
    }
    saveSettings({ notify_channels: picked }, this).then(function () {
      renderChannelBadge(picked);
    }).catch(function () {});
  });

  function renderChannelChecks(channels) {
    var set = {};
    (channels || []).forEach(function (c) { set[c] = true; });
    document.getElementById('ch-wechat').checked = !!set.wechat;
    document.getElementById('ch-qq').checked = !!set.qq;
    document.getElementById('ch-webhook').checked = !!set.webhook;
  }

  // ---------------- 启动 ----------------

  route();
  connectSSE();

  // 页面重新可见时刷新一次（手机切回前台）
  document.addEventListener('visibilitychange', function () {
    if (document.visibilityState === 'visible') {
      if (state.page === 'monitor') { loadRooms(); loadStats(); loadChannelBadge(); }
      else { loadRoomsForSettings(); loadEvents(); loadClawbot(); }
    }
  });

  // 兜底轮询：SSE 断开时也能看到状态（30 秒一次）
  setInterval(function () {
    if (state.page === 'monitor') { loadRooms(); loadStats(); }
  }, 30000);
})();
