// 明暗主题切换。
// 首屏的初始化写在各页 <head> 的内联脚本里，避免先画深色再闪成浅色；
// 这里只负责点击切换和「跟随系统」的后续变化。
(function () {
	var KEY = 'zybfq-theme';
	var root = document.documentElement;

	function stored() {
		try {
			return localStorage.getItem(KEY);
		} catch (e) {
			return null;
		}
	}

	function apply(theme) {
		root.setAttribute('data-theme', theme);
		var meta = document.querySelector('meta[name="theme-color"]');
		if (meta) meta.setAttribute('content', theme === 'light' ? '#f6f6f3' : '#08090a');
	}

	document.addEventListener('click', function (e) {
		var btn = e.target.closest('[data-theme-toggle]');
		if (!btn) return;

		var next = root.getAttribute('data-theme') === 'light' ? 'dark' : 'light';
		apply(next);
		try {
			localStorage.setItem(KEY, next);
		} catch (err) {}
	});

	if (!stored() && window.matchMedia) {
		var mq = window.matchMedia('(prefers-color-scheme: light)');
		var follow = function (ev) {
			if (!stored()) apply(ev.matches ? 'light' : 'dark');
		};
		if (mq.addEventListener) mq.addEventListener('change', follow);
		else if (mq.addListener) mq.addListener(follow);
	}
})();
