(function () {
  var menu = document.querySelector('[data-header-refresh]');
  var url = menu.dataset.headerRefresh;
  var fullStatus = url === '/run-status';
  var clock = document.querySelector('[data-clock]');
  var agentSummary = menu.querySelector('[data-agent-summary]');
  var agentError = menu.querySelector('[data-agent-error]');
  var agentRevision = menu.querySelector('[name="revision"]');
  var timer = null;
  var observing = false;

  document.getElementById('theme-toggle').addEventListener('click', function () {
    var next = document.documentElement.dataset.theme === 'dark' ? 'light' : 'dark';
    document.documentElement.dataset.theme = next;
    localStorage.setItem('moe-theme', next);
  });

  function paintBoard(m) {
    var cluster = document.querySelector('[data-serve-cluster]');
    if (cluster) cluster.textContent = m.__serve_cluster;
    var quota = document.querySelector('[data-pulse-quota]');
    if (quota) {
      quota.textContent = m.__pulse_quota || '';
      quota.hidden = !m.__pulse_quota;
    }
    var pause = document.getElementById('serve-pause');
    if (pause) {
      var active = m.__pause_active === 'true';
      pause.querySelector('[data-pause-summary]').textContent = m.__pause_summary;
      pause.querySelector('[data-pause-error]').textContent = m.__pause_error;
      pause.querySelector('[name="revision"]').value = m.__pause_revision;
      pause.querySelector('form').action = active ? '/serve/unpause' : '/serve/pause';
      var button = pause.querySelector('button');
      button.textContent = active ? 'Unpause' : 'Pause for 24 hours';
      button.disabled = !!m.__pause_error;
    }
    document.querySelectorAll('.run-status[data-key]').forEach(function (el) {
      var status = m[el.dataset.key];
      el.textContent = status ? status.summary : '';
    });
    document.querySelectorAll('[data-blocked-key]').forEach(function (el) {
      var status = m[el.dataset.blockedKey];
      el.hidden = !(status && status.stage_blocked);
    });
  }

  function tick() {
    if (document.hidden || observing) return;
    observing = true;
    fetch(url, {credentials: 'same-origin', cache: 'no-store'})
      .then(function (r) { return r.ok ? r.json() : null; })
      .then(function (m) {
        if (!m || document.hidden) return;
        clock.textContent = m.__clock;
        agentSummary.textContent = m.__agent_summary;
        agentError.textContent = m.__agent_error;
        agentRevision.value = m.__agent_revision;
        if (fullStatus) paintBoard(m);
      })
      .catch(function () {})
      .finally(function () { observing = false; });
  }

  function start() { if (!timer) timer = setInterval(tick, fullStatus ? 5000 : 60000); }
  document.addEventListener('visibilitychange', function () {
    if (document.hidden) {
      clearInterval(timer);
      timer = null;
    } else {
      tick();
      start();
    }
  });
  if (!document.hidden) start();
})();
