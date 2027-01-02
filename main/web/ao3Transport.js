import ky from 'ky';
import { Platform } from 'react-native';
import { diagEvent } from '../utils/diag';
import { NativeModules } from 'react-native';

// 【我方 ECH 接入点 · 2027-01-01 晚间真机根因修复】安卓业务请求走本文件的
// ky（OkHttp 工厂改写到本地 Go 代理），echKy.js 只在打开调试/导出页时才被
// import 加载——JS 带 DoH 参数调 EchProxyModule.start() 在日常使用中根本不
// 发生，Go 侧 activeDoH 恒为空、实时拉取 ECH 配置永远失败（晚间诊断实锤：
// 全程 no DoH endpoint configured + built-in 快照握手被拒）。
// 这里在安卓启动时主动把默认 DoH 端点（与 echKy.js DEFAULT_DOH_FALLBACKS
// 同值）带给 Go 代理；原生 EchProxyCore 内部已有 DEFAULT_DOH 兜底，本调用
// 主要是让 JS 配置段（用户在设置页改过的值）能优先生效并留日志证据。
// iOS 仍走 echKy 默认实例（模块加载即 initEch 带参启动），不受影响。
const ANDROID_DEFAULT_DOH =
  'https://pieqllv9i7.cloudflare-gateway.com/dns-query,' +
  'https://m2b4x7vw98.cloudflare-gateway.com/dns-query,' +
  'https://dz1598pphb.cloudflare-gateway.com/dns-query';

if (Platform.OS === 'android') {
  const mod = NativeModules.EchProxy;
  if (mod && typeof mod.start === 'function') {
    // 不 await：启动在原生侧幂等，后台线程完成后端口即可用；失败仅打日志，
    // 真实请求仍会经 OkHttp 工厂自愈（ensureStarted + DEFAULT_DOH 兜底）。
    mod
      .start(0, ANDROID_DEFAULT_DOH, '')
      .then(port => {
        diagEvent('ao3_transport_proxy_ready', {
          platform: 'android',
          port: String(port ?? ''),
          hasDoh: 'true',
        });
      })
      .catch(e => {
        diagEvent('ao3_transport_proxy_start_fail', {
          platform: 'android',
          error: String(e?.message ?? e).slice(0, 160),
        });
      });
  }
}

/**
 * AO3 唯一业务传输门面。
 *
 * 业务层禁止直接使用 fetch/ky/WebView；所有 AO3 请求先经过这里。
 * Android 底层由 React Native OkHttp 工厂统一接入 Conscrypt ECH；
 * iOS 底层由 echKy 统一接入 Go ECH 代理。
 *
 * 当前阶段：GET/POST 都先走同一个 ECH 网络客户端；H3 仍由 WebView
 * 静态资源拦截器单独使用，待统一响应模型完成后再切成 H3 主路。
 */
const nativeKy = Platform.OS === 'ios'
  ? require('./echKy').default
  // 超时对齐（2027-01-01 晚间真机 + 292 复盘）：Go 单次上游总预算 20s、
  // OkHttp callTimeout 75s。JS ky 超时须大于 Go 预算，让 Go 先回明确错误
  // （502 + stage 分类），JS 超时只作最后兜底，故 25s。retry:0 关闭 ky 内置
  // limit=2 重试——重试只由下方 ao3Request 统一层控制（GET 最多 3 次、
  // 间隔 600/1500ms），避免 ky×ao3Transport×Go 三层叠加成最坏 9 次上游
  // 请求、用户感知长时间转圈。冷启动预算耗尽时 Go 本地兜底立即建连，
  // 正常路径远在 15s 内，25s 不误杀。
  : ky.create({ timeout: 25000, retry: 0 });

const AO3_HOSTS = new Set([
  'archiveofourown.org',
  'www.archiveofourown.org',
]);

export function isAo3Url(url) {
  try {
    return AO3_HOSTS.has(new URL(url).hostname.toLowerCase());
  } catch {
    return false;
  }
}

function assertAo3(url) {
  if (!isAo3Url(url)) {
    throw new Error(`AO3Transport 拒绝非 AO3 地址: ${String(url).slice(0, 120)}`);
  }
}

export async function ao3Request(url, options = {}) {
  assertAo3(url);
  const method = String(options.method || 'GET').toUpperCase();
  diagEvent('ao3_transport_begin', {
    method,
    url: String(url).slice(0, 100),
    channel: 'unified-ech',
  });
  // 2027-01-01 稳定性：此前 retry:0 且统一层无重试，偶发抖动（超时/502/
  // 连接重置）直接失败表现为“偶然打不开”。改为仅 GET 做有限退避重试
  // （最多2次重试，间隔 600ms/1500ms），POST 不自动重试防重复提交；
  // HTTP 4xx（含 CF 挑战 403）不重试——那不是网络抖动，重试只会加重风控。
  const isGet = method === 'GET' || method === 'HEAD';
  const maxAttempts = isGet ? 3 : 1;
  let lastError;
  for (let attempt = 1; attempt <= maxAttempts; attempt++) {
    try {
      const response = await nativeKy(url, {
        ...options,
        method,
        retry: 0,
      });
      if (response.status >= 500 && attempt < maxAttempts) {
        diagEvent('ao3_transport_retry', {
          method,
          url: String(url).slice(0, 100),
          status: String(response.status),
          attempt: String(attempt),
          channel: 'unified-ech',
        });
        await sleep(attempt === 1 ? 600 : 1500);
        continue;
      }
      // 403 单独记一条：4xx 不重试（见上方注释），但要能从诊断区分
      // 挑战页/限流/路径拒绝。只记状态与 cf-mitigated 头是否存在，
      // 不记响应体与 cookie（Go 侧已有 body500 特征记录，两边互补）。
      if (response.status === 403) {
        let mitigated = '';
        try {
          mitigated = String(response.headers?.get?.('cf-mitigated') || '');
        } catch {}
        diagEvent('ao3_transport_403', {
          method,
          url: String(url).slice(0, 100),
          status: '403',
          cf_mitigated: mitigated.slice(0, 40),
          attempt: String(attempt),
          channel: 'unified-ech',
        });
      }
      diagEvent('ao3_transport_ok', {
        method,
        url: String(url).slice(0, 100),
        status: String(response.status),
        attempt: String(attempt),
        channel: 'unified-ech',
      });
      return response;
    } catch (error) {
      lastError = error;
      const msg = String(error?.message || error);
      // Go 代理把「Edge IP Restricted 换 IP 重试耗尽」回成 502 并在
      // 响应体写 edge_restricted（逐 IP 拒绝、非人机验证）。ky 抛错
      // 只带状态码文案、响应体需手动读——读一小段打标，让
      // requestManager 能显示可读原因而非 http_502。不重试：Go 已
      // 拉黑坏 IP 并换过线路，同请求在 JS 层再试只会重复撞墙。
      let edgeRestricted = false;
      try {
        const errResp = error?.response;
        if (errResp && typeof errResp.clone === 'function') {
          const probe = await errResp.clone().text();
          if (String(probe).includes('edge_restricted')) {
            edgeRestricted = true;
            diagEvent('ao3_transport_edge_restricted', {
              method,
              url: String(url).slice(0, 100),
              attempt: String(attempt),
              channel: 'unified-ech',
            });
          }
        }
      } catch {}
      const retryable =
        !edgeRestricted &&
        /timeout|timed out|502|503|525|network|reset|econn|fetch failed|request failed/i.test(msg);
      if (attempt < maxAttempts && retryable) {
        diagEvent('ao3_transport_retry', {
          method,
          url: String(url).slice(0, 100),
          error: msg.slice(0, 160),
          attempt: String(attempt),
          channel: 'unified-ech',
        });
        await sleep(attempt === 1 ? 600 : 1500);
        continue;
      }
      diagEvent('ao3_transport_fail', {
        method,
        url: String(url).slice(0, 100),
        error: msg.slice(0, 160),
        edgeRestricted: edgeRestricted ? 'true' : '',
        attempt: String(attempt),
        channel: 'unified-ech',
      });
      if (edgeRestricted) {
        const tagged = new Error('edge_restricted');
        tagged.name = 'EchFetchError';
        tagged.why = 'edge_restricted';
        tagged.cause = error;
        throw tagged;
      }
      throw error;
    }
  }
  throw lastError;
}

function sleep(ms) {
  return new Promise(resolve => setTimeout(resolve, ms));
}

export async function ao3Text(url, options = {}) {
  return ao3Request(url, options).then(response => response.text());
}

export default ao3Request;
