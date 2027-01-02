/**
 * 本机 AI 翻译调用：质量可控的翻译流程。
 *
 * 设计要点（为什么要重做）：
 *  - 本机模型是 HyMT 1.8B 2bit 量化，稳定性有限，实测会产出三类坏结果：
 *      ① 中途截断（原文没说完就停）② 混入其它语言/乱码 ③ 吐重复垃圾（*** 串）
 *  - 官方引擎的停止条件是"空串即结束"（反编译 InferenceEngineImpl 证实），
 *    所以坏结果只能在上层识别与补救，不能靠改停止条件。
 *  - 因此这里改为：批量求快 → 逐段质量校验 → 坏段降级单段重试 → 仍坏则留空。
 *    留空是刻意的 fail-closed：宁可这段不译（用户看到原文），也绝不显示垃圾译文。
 */
import { NativeModules } from 'react-native';
import { diagEvent } from '../../utils/diag';

let initDone = false;

/**
 * 翻译代际：每次开始一次新翻译就 +1。旧翻译在发下一个原生请求前发现
 * 自己过时了，就停发新请求、直接返回已有部分——原生引擎是单条跑道，
 * 不拦，后来的翻译要等整章跑完才有反应（就是用户说的"卡住"）。
 * 注意：进行中的那一次原生调用停不掉，只能不再发新的，所以最坏等一次调用。
 */
let epoch = 0;

/** 主动取消当前翻译（切页面时调；不调也能靠新翻译自动取代旧的）。 */
export function cancelDeviceTranslation() {
  epoch += 1;
  nativeCancelGeneration();
}

/** 原生跑道取消（fire-and-forget；进行中的 token 循环在下一次迭代退出）。 */
function nativeCancelGeneration() {
  try {
    const { Hymt } = NativeModules;
    if (Hymt && typeof Hymt.cancelGeneration === 'function') {
      Hymt.cancelGeneration().catch(() => {});
    }
  } catch {}
}

/**
 * 抢占跑道：取消正在进行的翻译并领一个新区号。
 * 调用方在开始一次新翻译前调它；循环里用 isCurrentTurn(myTurn) 自查。
 * 先 await 原生取消落地，再领号，避免自己的首个调用被自己的取消误杀。
 */
export async function takeTranslationTurn() {
  epoch += 1;
  try {
    const { Hymt } = NativeModules;
    if (Hymt && typeof Hymt.cancelGeneration === 'function') {
      await Hymt.cancelGeneration();
    }
  } catch {}
  epoch += 1;
  return epoch;
}

/** 这次翻译还是不是当前区号（被取代/取消后为 false）。 */
export function isCurrentTurn(id) {
  return id === epoch;
}

/**
 * ⚠️ 两端的原生方法名**不同**，这里统一：
 *   Android（HymtModule.kt）：Hymt.init()
 *   iOS（HymtModule.swift）：Hymt.setup()
 * 为什么 iOS 不叫 init —— RN 的 RCT_EXTERN_REMAP_METHOD(init, ...) 宏在展开时
 * 会撞上 ObjC 的 init 家族语法，实测直接报 "expected ')'" / "missing '@end'"
 * 让整个注册文件编不过。所以 iOS 侧公开名就叫 setup，差异在 JS 这一层抹平。
 */
export async function hymtInit(Hymt) {
  const fn = Hymt.init || Hymt.setup;
  if (typeof fn !== 'function') {
    throw new Error('本机模块不完整（缺 init/setup）');
  }
  return await fn.call(Hymt);
}

async function ensureInit() {
  const { Hymt } = NativeModules;
  if (!Hymt) throw new Error('本机模块不可用');
  if (initDone && (await Hymt.isReady())) return;
  const ok = await hymtInit(Hymt);
  if (!ok) throw new Error('模型加载失败');
  initDone = true;
}

export async function deviceReady() {
  try {
    const { Hymt } = NativeModules;
    if (!Hymt) return false;
    return await Hymt.isReady();
  } catch {
    return false;
  }
}

/** 每批段数。太大易超上下文且更容易漏段/串味；6 段是稳与快的折中。 */
const BATCH = 6;

/** 坏译文重试次数（每次用单段、更小的 maxTokens，减少跑偏）。 */
const RETRY = 2;

const CJK = /[\u3400-\u4dbf\u4e00-\u9fff\uf900-\ufaff]/;
/**
 * 明确「绝不该出现在中文译文里」的字符区（真机上确实出现过整段泰米尔文/西里尔文/控制符）。
 *
 * 【为什么从白名单改成黑名单】原实现是白名单：不在 ALLOWED 里的字符都算非法，
 * 占比 >12% 即判坏丢弃。而白名单**漏掉了中文排版常用的弯引号** “ ” ‘ ’（U+201C 等），
 * 短对话句的引号占比天然很高，于是被整段误杀：
 *      “我知道，”你轻声说道。            2/12 = 16.7%  → 判坏丢弃
 *      “你看起来好像不相信我。”           2/13 = 15.4%  → 判坏丢弃
 *      你短暂地与她对视，……“我正在努力。”  2/25 =  8.0%  → 正常通过
 * 真机后果：短句"明明翻好了却没有译文"，且**句子越短越容易被误杀**。
 * 黑名单只挡真正的乱码来源，正常标点/符号一律放行。
 */
const BAD_CHAR = /[\u0b80-\u0bff\u0400-\u04ff\u0530-\u058f\u0590-\u05ff\u0600-\u06ff\u0e00-\u0e7f\u0000-\u0008\u000b-\u001f\u007f\ufffd\u200b-\u200f\u202a-\u202e]/;

/**
 * 判断一段译文是否"不可信"。true = 应重试或丢弃。
 * 这些规则都来自真机上实际观察到的坏输出形态，不是凭空设想的。
 */
export function looksBrokenZh(zh, src) {
  const t = String(zh == null ? '' : zh).trim();
  if (!t) return true;

  // ① 乱码字符超标：混入泰米尔文/西里尔/控制字符等（真机截图里出现过整段泰米尔文）
  //    用黑名单 BAD_CHAR，不能用白名单 —— 白名单会把正常的中文标点判成"非法"（见上方注释）。
  let bad = 0;
  for (const ch of t) {
    if (BAD_CHAR.test(ch)) bad += 1;
  }
  if (bad / t.length > 0.12) return true;

  // ② 原文残留（中越/中英交错）：译文里混着大段原文没翻出来。
  //    真机截图（be60957，越南语作品）：译文段是「中文片段插进越南语单词中间」+
  //    越语声调字符被切成 †/◆ 的乱码，同一句中越混排。旧规则 ② 只在「译文零中文」
  //    时才数词数 —— 混排译文含少量中文（截图第2段 11 个汉字 / 92 个拉丁词）就整段放行。
  //    这里按「拉丁词残留量」判：正常中文译文合法保留的外来词（USB/VIP/iPhone/
  //    人名 Nam/Huy）只有个位数；原文残留是几十个词。
  //
  //    【短段放宽，64caec2 真机反馈修正】上一版用无门槛的比例/声调绝对阈值
  //    （词数/汉字>0.35、声调>=3），对短段必然误杀：短译文汉字本就只有几个，
  //    保留 1-2 个人名/外来词比例就超标；拟声段（如 "Rèèèè - ù ù ù!"）译文保留
  //    原词时声调字母天然 >=3。结果短段重试仍坏 → 留空只显示原文（"短的被无视"）。
  //    改为看绝对残留量并加长度门槛：比例规则只在汉字>=10 时判；声调规则要求
  //    声调>=6 且（汉字>=8 或 拉丁词>=6）；原样回吐（echo）单独判坏兜底短段。
  //    长段混排残留几十词/几十个声调字母，三条仍全中，拦截不回退。
  const srcStr = String(src || '');
  const srcHasCjk = CJK.test(srcStr);
  if (!srcHasCjk) {
    const latinWords = t.match(/[A-Za-zÀ-ỹ]+/g) || [];
    const cjkCount = (t.match(/[\u3400-\u4dbf\u4e00-\u9fff\uf900-\ufaff]/g) || []).length;
    const toneHits = (t.match(/[àáâãèéêìíòóôõùúýăđĩũơưạảấầẩẫậắằẳẵặẹẻẽếềểễệỉịọỏốồổỗộớờởỡợụủứừửữựỳỵỷỹ]/gi) || []).length;
    // 原样回吐：译文与原文仅空白/大小写差异且无新增中文 → 模型没翻（短段 echo 在此拦截，
    // 不靠比例/声调误杀带部分保留的正常短译文）
    const norm = s => s.toLowerCase().replace(/\s+/g, ' ').trim();
    if (norm(t) && norm(t) === norm(srcStr)) return true;
    if (latinWords.length >= 8) return true;
    if (cjkCount >= 10 && latinWords.length >= 4 && latinWords.length / cjkCount > 0.35) return true;
    if (toneHits >= 6 && (cjkCount >= 8 || latinWords.length >= 6)) return true;
    // †◆■ 等几何/标记符号：正常中文叙事不用，截图损坏译文里成对出现（m††Ư、s††◆ờng）
    if (/[†◆■□▲►◄▼●○◇★☆※]/.test(t)) return true;
  }
  // ②b 原文不是中文、译文里也没有任何中文 → 模型没在翻译（保留旧规则兜底）
  if (!CJK.test(t) && !srcHasCjk) {
    if (t.split(/\s+/).filter(Boolean).length > 12) return true;
  }

  // ③ 重复垃圾：连续 3 个以上星号/井号（真机出现过一大串 "* * *"）
  if (/[*#]{3,}/.test(t)) return true;

  // ④ 连续重复片段：同一 4~20 字片段重复 3 次以上（模型退化时的典型症状）
  if (/(.{4,20}?)\1{2,}/.test(t)) return true;

  // ⑤ 截断：原文以句末标点收尾，译文却没有句末标点且明显偏短。
  //    仅当原文较长（>40 字）时才判：短原文的合法短译文（"他站起来"）常无句末标点，
  //    无门槛会把短段误杀（64caec2 真机反馈）。
  //    【7efb671 真机反馈补强】旧版还要求译文 <10 字，截图半截译文（59字/原文240字，
  //    停在"有个醉"无标点）远超10字而整段放行、半截上屏。新增长度比例：原文>=80字
  //    且译文长度 < 原文*0.28 且无句末标点 → 判截断。越/英→中完整译文比例约0.3-0.5，
  //    半截约0.25落入区间；短段（原文<80）不用比例判，短段保护不变。
  //    代价：完整但无句末标点且比例<0.28的长译文会被判坏留空（fail-closed，只显示原文），
  //    优于半截上屏；调用层会先重试补译。
  const srcEnds = /[.!?"'”’)\]]\s*$/.test(String(src || '').trim());
  const zhEnds = /[。！？…”’"')）】》\]]\s*$/.test(t);
  const srcTrimLen = String(src || '').trim().length;
  if (srcEnds && !zhEnds && srcTrimLen > 40 && t.length < 10) return true;
  if (srcEnds && !zhEnds && srcTrimLen >= 80 && t.length < srcTrimLen * 0.28) return true;

  return false;
}

/**
 * 翻译单段，带质量校验与重试。
 * 返回可信译文；始终不可信则返回 ''（调用方保留原文）。
 */
async function translateOneVerified(Hymt, text, alive) {
  const maxTok = Math.max(192, Math.min(1024, text.length * 3));
  for (let attempt = 0; attempt <= RETRY; attempt += 1) {
    if (alive && !alive()) return '';
    let zh = '';
    try {
      // 首次用批量接口（内部走同一条生成路径），重试改用单段接口
      zh = attempt === 0
        ? String((await Hymt.translateBatch([text], maxTok))?.[0] || '')
        : String((await Hymt.translate(text, maxTok)) || '');
    } catch (e) {
      zh = '';
    }
    if (!looksBrokenZh(zh, text)) {
      return zh.trim();
    }
    diagEvent('hymt_quality', {
      attempt: attempt,
      in_len: text.length,
      out_len: String(zh || '').length,
      out_tail: String(zh || '').slice(-30),
    });
  }
  return '';
}

/**
 * 本机批量翻译（段落数组→译文数组）。
 * onProgress(done,total) 每段完成回调；坏段经重试仍不可信则留空（不显示垃圾）。
 * onItem(index, zh)：可选，某段定稿（成功或留空）时立即回调，供调用方逐段
 * 上屏（详情页标题/简介先出、章节名随后补）；回调抛错被吞，不影响主流程。
 * 注意本机是单跑道串行：onItem 只是提前通知已完成段，不改变串行与重试语义。
 */
export async function translateDevice(texts, onProgress, onItem) {
  await ensureInit();
  const { Hymt } = NativeModules;
  const my = await takeTranslationTurn();
  const alive = () => isCurrentTurn(my);
  const total = texts.length;
  const out = new Array(total).fill('');
  let done = 0;
  const emit = (i, zh) => {
    if (!onItem) return;
    try {
      onItem(i, zh);
    } catch {}
  };
  const tick = () => {
    done += 1;
    if (onProgress) onProgress(done, total);
  };

  for (let i = 0; i < total; i += BATCH) {
    // 被新翻译取代了：停发原生请求，直接返回已有部分（调用方照常用）
    if (!alive()) return out;
    // 收集本批非空段落（空段直接占位，不能进批，否则会打乱段数对应）
    const idx = [];
    const txt = [];
    for (let k = 0; k < BATCH && i + k < total; k += 1) {
      const t = texts[i + k];
      if (t && t.trim()) {
        idx.push(i + k);
        txt.push(t);
      } else {
        out[i + k] = '';
        emit(i + k, '');
        tick();
      }
    }
    if (!txt.length) continue;

    let batchZh = null;
    try {
      const zh = await Hymt.translateBatch(txt, 1024);
      if (zh && zh.length === txt.length) batchZh = zh;
    } catch (e) {
      batchZh = null;
    }

    for (let k = 0; k < idx.length; k += 1) {
      const src = txt[k];
      const cand = batchZh ? String(batchZh[k] || '').trim() : '';
      if (cand && !looksBrokenZh(cand, src)) {
        // 批量结果可信 → 直接采用（快路径）
        out[idx[k]] = cand;
      } else {
        // 批量结果不可信（或缺段）→ 单段重试；仍不可信则留空，保留原文
        if (cand) {
          diagEvent('hymt_quality', {
            attempt: -1,
            in_len: src.length,
            out_len: cand.length,
            out_tail: cand.slice(-30),
          });
        }
        out[idx[k]] = await translateOneVerified(Hymt, src, alive);
      }
      emit(idx[k], out[idx[k]]);
      tick();
    }
  }
  return out;
}
