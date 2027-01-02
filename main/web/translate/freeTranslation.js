/**
 * 免费翻译降级链（移植自 FluentRead freeTranslation.ts + free-translation.ts 思想）。
 * 顺序：谷歌 → 微软 → MyMemory，前一个抛错就换下一个。
 * 注意：这些请求走系统网络（非 ECH），Google 在墙内直连可能失败，
 * 会自动降级到下一个引擎。
 */
import {
  translateGoogle,
  translateMicrosoft,
  translateMicrosoftBatch,
  translateMyMemory,
} from './providers';

const ORDER = ['google', 'microsoft', 'myMemory'];

async function withConcurrency(items, limit, fn) {
  const results = new Array(items.length);
  let cursor = 0;
  async function worker() {
    while (cursor < items.length) {
      const i = cursor++;
      results[i] = await fn(items[i], i);
    }
  }
  await Promise.all(Array.from({ length: Math.min(limit, items.length) }, worker));
  return results;
}

async function translateOne(engine, text, fromLang, toLang) {
  switch (engine) {
    case 'google':
      return translateGoogle(text, fromLang, toLang);
    case 'microsoft':
      return translateMicrosoft(text, fromLang, toLang);
    case 'myMemory':
      return translateMyMemory(text, fromLang, toLang);
    default:
      throw new Error(`未知翻译引擎：${engine}`);
  }
}

/** 单段翻译：按顺序逐个引擎试，全部失败才抛错 */
export async function translateText(text, fromLang = 'en', toLang = 'zh-CN') {
  let lastError = null;
  for (const engine of ORDER) {
    try {
      return await translateOne(engine, text, fromLang, toLang);
    } catch (e) {
      lastError = e;
      console.log(`翻译引擎 ${engine} 失败，换下一个：${e.message}`);
    }
  }
  throw lastError || new Error('全部翻译引擎失败');
}

/**
 * 多段翻译：微软走批量，其他并发 3 路，每段独立降级。
 * onItem(index, zh)：可选，某段译好（或最终失败抛错前放弃）时立即回调，
 * 让调用方逐段上屏，不必等整批最慢的一段——这是详情页/阅读页
 * “等太久”的主要体感来源之一。回调抛错被吞掉，绝不拖垮翻译主链路。
 * 批量成功时按顺序逐个回调；逐段失败的段落以空串回调（与返回值一致）。
 */
export async function translateTexts(texts, fromLang = 'en', toLang = 'zh-CN', onItem = null) {
  if (texts.length === 0) return [];
  const emit = (i, zh) => {
    if (!onItem) return;
    try {
      onItem(i, zh);
    } catch {}
  };
  // 先试微软批量，一次搞定
  try {
    const batch = await translateMicrosoftBatch(texts, fromLang, toLang);
    batch.forEach((zh, i) => emit(i, zh));
    return batch;
  } catch (e) {
    console.log(`微软批量失败，切逐段降级：${e.message}`);
  }
  return withConcurrency(texts, 3, async (t, i) => {
    try {
      const zh = await translateText(t, fromLang, toLang);
      emit(i, zh);
      return zh;
    } catch (e) {
      // 单段全引擎失败：回调空串让调用方立刻收起该段占位，不必等整批；
      // 同时把异常原样抛给 Promise.all（与原行为一致，整批以失败收尾）。
      emit(i, '');
      throw e;
    }
  });
}
