/*
 * 前后端分离部署时，这里配置 API 地址。
 *
 * - 用域名（EdgeOne / CDN）打开时，连下面 apiBase 写的地址
 * - 用 localhost / 127.0.0.1 / 直接双击 html 打开时，自动连本机 8000 端口
 *
 * 换后端域名只改这一行。
 */
(function () {
  var host = location.hostname;
  var isLocal = (host === 'localhost' || host === '127.0.0.1' || host === '[::1]' || host === '');
  window.__CONFIG__ = {
    apiBase: isLocal ? 'http://127.0.0.1:8000' : 'https://class-api.mcxiaochen.top'
  };
})();
