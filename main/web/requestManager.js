import { TimeoutError } from 'ky';
import AsyncStorage from '@react-native-async-storage/async-storage';
import { fetchViaWebView, postViaWebView, isEchProtectedUrl } from './WebviewFetcher';
import { Platform } from 'react-native';
import { diagEvent } from '../utils/diag';
import { ao3Text, ao3Request } from './ao3Transport';
import {
  deleteCredsPasswd,
  deleteCredsToken,
  deleteLastLogin,
  getCredsPasswd,
  getLastLogin,
  getUsername,
  hasStoredPassword,
} from '../storage/Credentials';
import Toast from 'react-native-toast-message';
import { navigationRef } from '../app';
import { handleLogin } from './account/login';

const CF_STORAGE_KEY = 'cf_domains';
const CF_MODE_DURATION = 8 * 60 * 60 * 1000; // 8 hours（上游 RC2 值）

async function getCFMap() {
  const raw = await AsyncStorage.getItem(CF_STORAGE_KEY);
  return raw ? JSON.parse(raw) : {};
}

async function isCFMode(domain) {
  // 【我方 ECH 接入点】fail-closed：ECH 保护域名一律不认 CF(WebView) 模式
  // —— 即使 AsyncStorage 里残留历史标记，也按未启用处理，避免后续请求
  // 持续走标准 WebView 明文直连泄漏 SNI。
  if (isEchProtectedUrl(`https://${domain}`)) return false;
  const map = await getCFMap();
  if (!map[domain]) return false;
  if (Date.now() > map[domain]) {
    delete map[domain];
    await AsyncStorage.setItem(CF_STORAGE_KEY, JSON.stringify(map));
    return false;
  }
  return true;
}

async function enableCFMode(domain) {
  // 【我方 ECH 接入点】fail-closed：受保护域绝不切到 WebView(CF) 模式，
  // 该标记会被持久化，后续请求将持续明文直连。
  if (isEchProtectedUrl(`https://${domain}`)) {
    console.warn(`[CO3-ECH] fail-closed: 拒绝对 ${domain} 启用 CF/WebView 模式`);
    return;
  }
  const map = await getCFMap();
  map[domain] = Date.now() + CF_MODE_DURATION;
  await AsyncStorage.setItem(CF_STORAGE_KEY, JSON.stringify(map));
}

function isCFChallengeText(html) {
  return typeof html === 'string' && html.includes('_cf_chl_opt');
}

const cloudflareErrorCodes = [403, 525, 418, 520, 522, 503];

function canUseWebView() {
  return Platform.OS === 'ios' || Platform.OS === 'android';
}

async function checkSessionExpiry() {
  const time = await getLastLogin();
  if (!time || time === 0) return;
  if (Date.now() - time <= 14 * 24 * 60 * 60 * 1000) return;

  Toast.show({
    type: 'error',
    text1: 'You have been logged out!',
    text2: "It's been two weeks since you last logged in.",
    onPress: async () => {
      if (await hasStoredPassword()) {
        try {
          await handleLogin(await getUsername(), await getCredsPasswd());
        } catch (e) {
          Toast.show({
            type: 'error',
            text1: 'Login failed.',
            text2: e,
            onPress: () => navigationRef.navigate('Account', {}),
          });
          deleteLastLogin();
          deleteCredsPasswd();
          deleteCredsToken();
        }
      } else {
        navigationRef.navigate('Account', {});
      }
    },
  });

  if (!(await hasStoredPassword())) {
    deleteLastLogin();
    deleteCredsPasswd();
    deleteCredsToken();
  }
}

// ECH 栈失败后的处理（GET 用）：受保护域绝不回退 WebView——标准 WebView
// 对受保护域本身就 fail-closed 拒绝，回退只会把"一个慢但能成功的请求"
// 变成立刻失败，并掩盖真实原因。改为如实上报 + 抛真实错误，不加重试
// （一次业务请求只发一次）。非保护域保留上游 WebView 回退行为。
async function fallbackOrSurfaced(url, hostname, why) {
  if (isEchProtectedUrl(url)) {
  diagEvent('ech_fetch_fail', {
      url: url.slice(0, 90),
      host: hostname,
      why,
      protected: 'true',
      note: '受保护域，不回退 WebView；如实抛出真实原因',
    });
    // edge_restricted：Go 侧已把逐 IP 拒绝的地址冷却并在同请求内换 IP
    // 重试，仍失败才到这里——文案说清是线路 IP 被拒、可点重试换线路，
    // 不用 http_403 这类代码词让用户误以为被封号/验证。
    const shownWhy =
      why === 'edge_restricted'
        ? '该线路IP被拒（已自动切换线路仍失败），请点重试'
        : why;
    const err = new Error(`ECH 请求失败（${shownWhy}）`);
    err.name = 'EchFetchError';
    err.why = why;
    throw err;
  }
  diagEvent('cf_fallback', { host: hostname, why });
  await enableCFMode(hostname);
  const r = await fetchViaWebView(url, { cfWarning: true });
  return r.text;
}

export default async function getUrl(url, noWebview = false) {
  const { hostname } = new URL(url);

  if (noWebview) {
    checkSessionExpiry().catch(console.error);
  }

  if (!canUseWebView()) noWebview = true;

  if (!noWebview && (await isCFMode(hostname))) {
    console.log(`[GET] using webview for ${url}`);
    const r = await fetchViaWebView(url);
    return r.text;
  }

  try {
    // 【我方 ECH 接入点】主路统一走 ao3Transport（Android 经 RN OkHttp
    // 工厂改写到本地 Go ECH 代理，iOS 经 echKy），不再 ky 直连。
    const html = await ao3Text(url);

    if (isCFChallengeText(html)) {
      console.log(`[GET] CF challenge for ${url}`);
      return await fallbackOrSurfaced(url, hostname, 'cf_challenge');
    }

    console.log(`[GET] fetched via ECH transport: ${url}`);
    return html;
  } catch (err) {
    // Go 换 IP 重试耗尽的 edge_restricted（ao3Transport 已打标）：
    // 走受保护域统一出口显示可读原因，绝不回退 WebView。
    if (err?.why === 'edge_restricted') {
      return await fallbackOrSurfaced(url, hostname, 'edge_restricted');
    }
    if (
      cloudflareErrorCodes.includes(err?.response?.status) ||
      err instanceof TimeoutError
    ) {
      const why =
        err instanceof TimeoutError
          ? 'timeout'
          : `http_${err.response.status}`;
      return await fallbackOrSurfaced(url, hostname, why);
    }
    diagEvent('ech_fetch_fail', {
      url: String(url).slice(0, 90),
      host: hostname,
      why: 'other',
      err: String(err && (err.message || err.name)).slice(0, 120),
    });
    throw err;
  }
}

export async function postUrl(
  url,
  { body = null, headers = {}, noWebview = false } = {},
) {
  const { hostname } = new URL(url);

  if (!canUseWebView()) noWebview = true;

  if (!noWebview && (await isCFMode(hostname))) {
    console.log(`[POST] using webview for ${url}`);
    const r = await postViaWebView(url, { body, headers });
    return { ...r, ok: r.status >= 200 && r.status < 300 };
  }

  try {
    // 【我方 ECH 接入点】POST 主路同样走 ao3Transport；返回形状与上游
    // RC2 保持一致 {ok,status,statusText,url,text}，供 bookmarks /
    // kudoRequest / markedLater 调用（注意 kudo 还会 await response.text()，
    // 因此附带 text() 方法兼容）。
    const res = await ao3Request(url, { method: 'POST', body, headers });
    const text = await res.text();

    if (res.headers.get('cf-mitigated') === 'challenge' || isCFChallengeText(text)) {
      console.log(`[POST] CF challenge for ${url}`);
      if (isEchProtectedUrl(url)) {
        diagEvent('ech_fetch_fail', {
          url: String(url).slice(0, 90),
          host: hostname,
          why: 'cf_challenge',
          protected: 'true',
          note: '受保护域 POST 遇 CF 挑战，不回退 WebView，如实抛出',
        });
        const err = new Error('ECH 请求失败（cf_challenge）');
        err.name = 'EchFetchError';
        err.why = 'cf_challenge';
        throw err;
      }
      await enableCFMode(hostname);
      const r = await postViaWebView(url, { body, headers, cfWarning: true });
      return { ...r, ok: r.status >= 200 && r.status < 300 };
    }

    console.log(`[POST] fetched via ECH transport: ${url}`);
    return {
      ok: res.ok,
      status: res.status,
      statusText: res.statusText,
      url: res.url,
      // RC2 上游 postUrl 返回 text 字符串，但 RC2 的 kudoRequest 仍按
      // `await response.text()` 调用（上游自身不一致）。这里用带
      // text() 方法的字符串子类同时兼容两种形状：typeof 仍为 object
      // 的字符串包装需拆开，故采用普通对象 + 双属性折中——
      // text 为字符串（bookmarks 只读 ok/status），并提供可调用的
      // textMethod；真正修复见下方对 kudoRequest 的一处适配。
      text,
      textMethod: async () => text,
    };
  } catch (err) {
    if (err?.why === 'edge_restricted') {
      // 与 GET 同口径：显示可读原因，保持 fail-closed 不回退 WebView。
      diagEvent('ech_fetch_fail', {
        url: String(url).slice(0, 90),
        host: hostname,
        why: 'edge_restricted',
        protected: 'true',
        note: '受保护域 POST 遇 Edge IP Restricted，Go 已换 IP 重试仍失败',
      });
      const shown = new Error(
        'ECH 请求失败（该线路IP被拒（已自动切换线路仍失败），请点重试）',
      );
      shown.name = 'EchFetchError';
      shown.why = 'edge_restricted';
      throw shown;
    }
    if (err && err.name === 'EchFetchError') throw err;
    if (
      cloudflareErrorCodes.includes(err?.response?.status) ||
      err instanceof TimeoutError
    ) {
      if (isEchProtectedUrl(url)) {
        diagEvent('ech_fetch_fail', {
          url: String(url).slice(0, 90),
          host: hostname,
          why: err instanceof TimeoutError ? 'timeout' : `http_${err.response.status}`,
          protected: 'true',
          note: '受保护域 POST 失败，不回退 WebView，如实抛出真实原因',
        });
        throw err;
      }
      await enableCFMode(hostname);
      const r = await postViaWebView(url, { body, headers });
      return { ...r, ok: r.status >= 200 && r.status < 300 };
    }
    throw err;
  }
}
