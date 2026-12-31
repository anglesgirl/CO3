import ky from 'ky';
import { Platform } from 'react-native';
import { diagEvent } from '../utils/diag';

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
  : ky.create({ timeout: 30000 });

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
      const retryable =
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
        attempt: String(attempt),
        channel: 'unified-ech',
      });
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
