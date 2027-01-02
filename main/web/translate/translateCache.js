/**
 * 翻译结果缓存：按「目标语言 + 原文」存已通过质量门禁的译文。
 *
 * 为什么要缓存：此前无任何缓存——同一标题/章节名/段落每次都重翻，
 * 详情页每次点翻译、阅读页每次进章都从零等。本机推理每段数秒起，
 * 重翻就是白白干等；在线引擎同样有网络往返与配额消耗。
 *
 * 设计：
 *  - 键 = 目标语言 + 原文的 FNV-1a 哈希；值同时存归一化原文，命中时
 *    必须原文一致才算命中（防 32 位哈希碰撞把别段译文串进来）。
 *  - 只存「非空」译文；调用方仍会对命中译文再过 looksBrokenZh，
 *    所以坏译文永不入缓存、门禁判定不被绕过，失败语义保持原样。
 *  - 内存 Map + AsyncStorage 持久化（冷启动后仍可命中）；条数上限 500，
 *    超限淘汰最旧条目，避免无限增长。
 *  - 所有读写失败都静默吞掉：缓存只是加速手段，挂了绝不能拖垮翻译主链路。
 */
import AsyncStorage from '@react-native-async-storage/async-storage';

const CACHE_KEY = 'co3_translate_cache_v1';
const MAX_ENTRIES = 500;

// 原文空白归一：换行/多空格差异不应导致缓存未命中
function normalizeText(text) {
  return String(text || '').replace(/\s+/g, ' ').trim();
}

// FNV-1a 32 位哈希（键里只放哈希，原文不落键名；值里另存原文校验防碰撞）
function fnv1a(str) {
  let h = 0x811c9dc5;
  for (let i = 0; i < str.length; i += 1) {
    h ^= str.charCodeAt(i);
    h = Math.imul(h, 0x01000193) >>> 0;
  }
  return h.toString(36);
}

function cacheKey(sourceText, toLang) {
  return `${toLang || 'zh-CN'}:${fnv1a(normalizeText(sourceText))}`;
}

// 内存层：key -> {s: 归一化原文, zh: 译文}；loaded 表示已从 AsyncStorage 读入
const memory = new Map();
let loaded = false;
let loadPromise = null;

async function ensureLoaded() {
  if (loaded) return;
  if (!loadPromise) {
    loadPromise = (async () => {
      try {
        const raw = await AsyncStorage.getItem(CACHE_KEY);
        if (raw) {
          const obj = JSON.parse(raw);
          if (obj && typeof obj === 'object') {
            Object.entries(obj).forEach(([k, v]) => {
              if (v && typeof v.s === 'string' && typeof v.zh === 'string' && v.zh) {
                memory.set(k, v);
              }
            });
          }
        }
      } catch {}
      loaded = true;
    })();
  }
  await loadPromise;
}

let persistTimer = null;
function schedulePersist() {
  if (persistTimer) return;
  persistTimer = setTimeout(() => {
    persistTimer = null;
    persistNow().catch(() => {});
  }, 300);
}

async function persistNow() {
  try {
    const obj = {};
    memory.forEach((v, k) => {
      obj[k] = v;
    });
    await AsyncStorage.setItem(CACHE_KEY, JSON.stringify(obj));
  } catch {}
}

function lookup(sourceText, toLang) {
  const norm = normalizeText(sourceText);
  if (!norm) return null;
  const hit = memory.get(cacheKey(sourceText, toLang));
  // 哈希碰撞防护：归一化原文不一致视为未命中
  if (hit && hit.s === norm) return hit.zh;
  return null;
}

/** 读一条缓存译文（无则 null）。读失败返回 null，绝不抛错。 */
export async function getCachedTranslation(sourceText, toLang) {
  try {
    await ensureLoaded();
    return lookup(sourceText, toLang);
  } catch {
    return null;
  }
}

/** 写一条缓存译文（空译文不存）。写失败静默。 */
export async function putCachedTranslation(sourceText, zh, toLang) {
  try {
    const text = String(zh || '').trim();
    const norm = normalizeText(sourceText);
    if (!text || !norm) return;
    await ensureLoaded();
    const key = cacheKey(sourceText, toLang);
    // 刷新到最新位置（Map 插入顺序即淘汰顺序）
    if (memory.has(key)) memory.delete(key);
    memory.set(key, { s: norm, zh: text });
    while (memory.size > MAX_ENTRIES) {
      memory.delete(memory.keys().next().value);
    }
    schedulePersist();
  } catch {}
}

/** 批量读：返回与输入一一对应的译文数组（未命中为 null）。 */
export async function getCachedTranslations(texts, toLang) {
  const out = new Array(texts.length).fill(null);
  try {
    await ensureLoaded();
    texts.forEach((t, i) => {
      out[i] = lookup(t, toLang);
    });
  } catch {}
  return out;
}
