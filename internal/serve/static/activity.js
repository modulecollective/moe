(() => {
  if (typeof ResizeObserver !== 'function') return;

  const chart = document.querySelector('.activity-chart');
  const {counts, live, columns} = JSON.parse(chart.querySelector('script[type="application/json"]').textContent);
  const measure = chart.querySelector('.activity-measure');
  const maxHeight = columns[0].length - 1;
  let output = chart.querySelector('.banner-art');
  let days = 0;

  const resize = () => {
    const width = chart.getBoundingClientRect().width;
    const cell = measure.getBoundingClientRect().width;
    if (!(width > 0 && cell > 0)) return;

    const nextDays = Math.min(counts.length, Math.max(1, Math.floor(width / cell) - 4));
    if (nextDays === days) return;

    const visible = counts.slice(-nextDays);
    const peak = Math.max(...visible);
    const next = document.createElement('div');
    next.className = 'banner-art';

    if (peak > 0) {
      const bars = document.createElement('div');
      bars.className = 'activity-bars';
      bars.setAttribute('aria-hidden', 'true');
      visible.forEach((count, day) => {
        const column = document.createElement('div');
        column.className = 'activity-column';
        const height = Math.round(count * maxHeight / peak);
        const mode = live && day === visible.length - 1 ? 1 : 0;
        for (const {glyph, class: band} of columns[mode][height]) {
          const span = document.createElement('span');
          if (band) span.className = band;
          span.textContent = glyph;
          column.append(span);
        }
        bars.append(column);
      });
      next.append(bars);
    }

    const caption = document.createElement('div');
    caption.className = 'activity-caption';
    caption.textContent = `activity · last ${nextDays} days · ${peak > 0 ? `peak ${peak} runs/day` : '(quiet)'}`;
    next.append(caption);
    output.replaceWith(next);
    output = next;
    days = nextDays;
  };

  const observer = new ResizeObserver(resize);
  observer.observe(chart);
  observer.observe(measure);
  resize();
})();
