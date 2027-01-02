import React, { useCallback, useEffect, useRef, useState } from 'react';
import {
  ActivityIndicator,
  Animated,
  FlatList,
  Linking,
  Modal,
  NativeEventEmitter,
  NativeModules,
  Platform,
  StatusBar,
  StyleSheet,
  Text,
  TouchableOpacity,
  View,
} from 'react-native';
import { GestureHandlerRootView } from 'react-native-gesture-handler';
import { WebView } from 'react-native-webview';
import Icon from 'react-native-vector-icons/MaterialIcons';
import Svg, { Circle } from 'react-native-svg';
import Slider from '@react-native-community/slider';
import { CommentsScreen } from '../components/Reader/commentsScreen';
import { getJsonSettings } from '../storage/jsonSettings';
import Toast from 'react-native-toast-message';
import { useTranslation } from 'react-i18next';
import { openEchBrowser } from '../components/EchBrowser';
import {
  looksBrokenZh,
  hymtInit,
  takeTranslationTurn,
  isCurrentTurn,
  cancelDeviceTranslation,
} from '../web/translate/deviceTranslate';
import { diagEvent } from '../utils/diag';
import AsyncStorage from '@react-native-async-storage/async-storage';
import { useNavigation } from '@react-navigation/native';

const PULL_THRESHOLD = 150;
const PROGRESS_SAVE_DEBOUNCE = 1000;
// ---- 本页翻译用注入脚本 ----
// 从已渲染的 DOM 提取段落（保证与屏幕上的段一一对应），并打上序号，
// 后续译文就按这个序号插到对应段落下方。
//
// 注意：AO3 原文里本来就有**空的 <p>**，必须跳过 —— 否则会给它们也插占位符，
// 看起来就是凭空多出来的空行。同时返回**真实 DOM 索引**，因为跳过空段后
// 数组下标不再等于 DOM 序号，用下标会让译文插错位置。
const EXTRACT_SEGS_JS = `
(function(){
  try {
    // 【关键修复】排除我们自己注入的译文节点：重进/重翻时它们还在 DOM 里，
    // 不排除就会被当成原文抓去翻译——中文当源文再翻一次，又写回错位，
    // 就是截图里那种中法混杂、原文重复。排除后多次提取结果完全一致。
    var ps = Array.prototype.slice.call(document.querySelectorAll('p:not(.co3-trans)'));
    var items = [];
    var idxs = [];
    for (var i = 0; i < ps.length; i++) {
      var t = (ps[i].textContent || '').trim();
      if (!t) continue;               // 跳过空段落，避免凭空多出空行
      ps[i].setAttribute('data-co3seg', String(i));
      items.push(t);
      idxs.push(i);
    }
    if (window.ReactNativeWebView) {
      window.ReactNativeWebView.postMessage(
        JSON.stringify({ type: 'co3_segments', items: items, idxs: idxs })
      );
    }
  } catch (e) {}
})();
true;`;

/** 移除某段的译文节点（该段翻译失败时用，避免留下空节点/占位 "…"）。 */
const removeTransJs = (i) => `
(function(){
  var el = document.querySelector('[data-co3seg="${i}"]');
  if (!el || !el.parentNode) return;
  var t = el.parentNode.querySelector('.co3-trans[data-for="${i}"]');
  if (t && t.parentNode) t.parentNode.removeChild(t);
})();`;

// 【不再按长度切块（2026-09-11 用户明确要求）】
// 原先为了"避免长时间静默"会把长段落按句读切成 <=320 字符的块分别翻译。
// 但切块会**切断上下文**（指代、语气、承接关系都断），用户原话：
// "强行切开容易翻译错乱"。
// 现在改为：**整段一次翻译**；静默期间该段显示 ⌛，用户据此可知"正在翻译，不是卡死"。
// 取舍：长段落要等十几秒，但译文质量优先。
const splitLongText = (text) => [String(text || '')];

// 翻译前：给每段在**下方留出空位**（占位符），用户立刻能看到"这里会出译文"，
// 而不是盯着没有变化的原文干等。
// 参数是**真实 DOM 序号数组**（已跳过空段落），避免给空段插空行。
const placeholdersJs = (idxs) => `
(function(){
  var list = ${JSON.stringify(idxs)};
  for (var k = 0; k < list.length; k++) {
    var i = list[k];
    var el = document.querySelector('[data-co3seg="' + i + '"]');
    if (!el || !el.parentNode) continue;
    var old = el.parentNode.querySelector('.co3-trans[data-for="' + i + '"]');
    if (old) {
      // 【绝不能重置已有译文】本脚本可能被再次执行（重进页面/重跑翻译）。
      // 若该段已有正式译文（非 pending，且不是占位符号），必须原样保留 ——
      // 否则表现为"翻到后面时，前面翻好的段落突然变回占位"。
      var oc = String(old.className || '');
      var ot = String(old.textContent || '').trim();
      if (oc.indexOf('co3-pending') < 0 && ot && ot !== '⌛' && ot !== '…') continue;
      if (old.parentNode) old.parentNode.removeChild(old);
    }
    var d = document.createElement('p');
    d.className = 'co3-trans co3-pending';
    d.setAttribute('data-for', String(i));
    d.textContent = '⌛';
    el.parentNode.insertBefore(d, el.nextSibling);
  }
})();`;

/**
 * 把某段标记为"正在翻译"：占位显示 ⌛。
 * 已有正式译文的段落不受影响（不会退回占位）。
 */
const setSegmentPendingJs = (i) => `
(function(){
  var el = document.querySelector('[data-co3seg="${i}"]');
  if (!el || !el.parentNode) return;
  var t = el.parentNode.querySelector('.co3-trans[data-for="${i}"]');
  if (t) {
    var oc = String(t.className || '');
    var ot = String(t.textContent || '').trim();
    if (oc.indexOf('co3-pending') < 0 && ot && ot !== '⌛' && ot !== '…') return;
  }
  if (!t) {
    t = document.createElement('p');
    t.setAttribute('data-for', '${i}');
    el.parentNode.insertBefore(t, el.nextSibling);
  }
  t.className = 'co3-trans co3-pending';
  t.textContent = '⌛';
})();`;

/**
 * 把第 i 段的译文**就地更新**（流式：每批 token 到达都覆盖同一个节点，
 * 表现为"边翻边写"）。pending=true 保留未完成样式。
 */
const updateTransJs = (i, text, pending) => `
(function(){
  var el = document.querySelector('[data-co3seg="${i}"]');
  if (!el || !el.parentNode) return;
  var t = el.parentNode.querySelector('.co3-trans[data-for="${i}"]');
  if (!t) {
    t = document.createElement('p');
    t.className = 'co3-trans';
    t.setAttribute('data-for', '${i}');
    el.parentNode.insertBefore(t, el.nextSibling);
  }
  t.className = 'co3-trans${pending ? ' co3-pending' : ''}';
  t.textContent = ${JSON.stringify(String(text == null ? '' : text))};
})();`;

// 单块流式翻译超时（兜底防真楔死；正常慢不误杀）：超时即抛，由调用方按取消/失败处理。
// 原生单次调用停不掉，超时只能让 JS 不再死等，finally 照常清状态，按钮和进度永不卡死。
const STREAM_TIMEOUT_MS = 180000;
function streamWithTimeout(promise, ms = STREAM_TIMEOUT_MS) {
  let timer = null;
  const timeout = new Promise((_, reject) => {
    timer = setTimeout(() => reject(new Error('stream timeout')), ms);
  });
  return Promise.race([promise, timeout]).finally(() => {
    if (timer) clearTimeout(timer);
  });
}


const PullIndicator = ({ progress, theme }) => {
  const size = 60;
  const strokeWidth = 5;
  const radius = (size - strokeWidth) / 2;
  const circumference = radius * 2 * Math.PI;
  const strokeDashoffset = circumference - circumference * progress;

  return (
    <View style={styles.pullIndicatorContainer}>
      <Svg width={size} height={size} viewBox={`0 0 ${size} ${size}`}>
        <Circle
          cx={size / 2}
          cy={size / 2}
          r={size / 2}
          fill={theme.cardBackground}
        />
        <Circle
          stroke={theme.primaryColor}
          fill="transparent"
          cx={size / 2}
          cy={size / 2}
          r={radius}
          strokeWidth={strokeWidth}
          strokeDasharray={circumference}
          strokeDashoffset={strokeDashoffset}
          strokeLinecap="round"
          transform={`rotate(-90 ${size / 2} ${size / 2})`}
        />
      </Svg>
      <Icon
        name="arrow-upward"
        size={28}
        color={theme.primaryColor}
        style={styles.pullIndicatorIcon}
      />
    </View>
  );
};

const ChapterReader = ({
                         currentTheme,
                         workId,
                         workTitle,
                         chapterTitle,
                         chapterID,
                         htmlContent,
                         currentChapterIndex,
                         totalChapters,
                         hasNextChapter,
                         hasPreviousChapter,
                         onNextChapter,
                         onPreviousChapter,
                         onProgressUpdate,
                         progressDAO,
                         historyDAO,
                         settingsDAO,
                         setScreens,
                         libraryDAO,
                         kudoHistoryDAO,
                         chapterDAO,
                         workDAO,
                         chapterList,
                         onSelectChapter,
                       }) => {
  const { t } = useTranslation();

  const [barsVisible, setBarsVisible] = useState(false);
  const [scrollProgress, setScrollProgress] = useState(0);
  const [pullDistance, setPullDistance] = useState(0);
  const [webViewReady, setWebViewReady] = useState(false);
  const [isIncognitoMode, setIsIncognitoMode] = useState(false);
  const [commentsVisible, setCommentsVisible] = useState(false);
  const [chaptersVisible, setChaptersVisible] = useState(false);
  const [initialProgressLoaded, setInitialProgressLoaded] = useState(false);
  const [initialScrollAttempted, setInitialScrollAttempted] = useState(false);
  const [size, setSize] = useState(1);
  const [jsonSettings, setJsonSettings] = useState();

  const [modifiedHtmlContent, setModifiedHtmlContent] = useState(htmlContent);

  const fadeAnim = useRef(new Animated.Value(0)).current;
  const webViewRef = useRef(null);
  // 本页翻译状态：原文保留，译文逐段追加在下方
  const [translating, setTranslating] = useState(false);
  const [translated, setTranslated] = useState(false);
  // 翻译进度 {done,total}；null 表示未在翻译。用于驱动顶部进度提示
  const [translateProgress, setTranslateProgress] = useState(null);
  const translatingRef = useRef(false);
  // 用户主动离开本页（返回 / 切章）时置位：
  // ① 之后的失败**不算"翻译失败"**（原实现会误报，用户实测反馈"主动退出不该提示失败"）；
  // ② 停止继续往（可能已卸载的）WebView 注入译文。
  const translateCancelledRef = useRef(false);
  // 分块翻译时的前缀累积：{ DOM序号: 已翻完的块 }，使同一段的后续块接在已有译文后面
  const segmentPrefixRef = useRef({});
  const pendingSegsRef = useRef(null);
  const progressSaveTimeoutRef = useRef(null);
  const lastSavedProgressRef = useRef(0);

  const navigation = useNavigation();

  function onBack() {
    navigation.goBack();
  }

  // Apply the word replacer rule
  useEffect(() => {
    AsyncStorage.getItem('WordReplaceRules').then(rulesString => {
      if (!rulesString) {
        setModifiedHtmlContent(htmlContent);
        return;
      }

      let rules;
      try {
        rules = JSON.parse(rulesString);
      } catch (e) {
        console.warn('Failed to parse WordReplaceRules:', e);
        setModifiedHtmlContent(htmlContent);
        return;
      }

      if (!Array.isArray(rules) || rules.length === 0) {
        setModifiedHtmlContent(htmlContent);
        return;
      }

      let result = htmlContent;

      for (const rule of rules) {
        const { match, replace, caseSensitive, useRegex } = rule;

        if (!match) continue;

        let pattern;

        try {
          if (useRegex) {
            pattern = new RegExp(match, caseSensitive ? 'g' : 'gi');
          } else {
            const escaped = match.replace(/[.*+?^${}()|[\]\\]/g, '\\$&');
            pattern = new RegExp(escaped, caseSensitive ? 'g' : 'gi');
          }

          result = result.replace(pattern, replace ?? '');
        } catch (e) {
          console.warn(
            `Invalid word replacer rule "${rule.title || match}":`,
            e,
          );
        }
      }

      setModifiedHtmlContent(result);
    });
  }, [htmlContent]);

  // Load settings when component mounts
  useEffect(() => {
    const loadSettings = async () => {
      try {
        const settings = await settingsDAO.getSettings();
        setIsIncognitoMode(settings.isIncognitoMode);
        setSize(settings.fontSize);
        setJsonSettings(await getJsonSettings());
      } catch (error) {
        console.error('Error loading settings:', error);
      }
    };

    loadSettings();
  }, [settingsDAO]);

  // Load initial progress when chapterID changes and not in incognito
  useEffect(() => {
    const loadInitialProgress = async () => {
      if (isIncognitoMode) {
        setInitialProgressLoaded(true);
        setScrollProgress(0); // Ensure progress is 0 in incognito
        lastSavedProgressRef.current = 0;
        return;
      }

      if (progressDAO && chapterID) {
        try {
          const savedProgress = await progressDAO.get(workId, chapterID);
          setScrollProgress(savedProgress);
          lastSavedProgressRef.current = savedProgress;
          sendWebViewCommand('scroll')
          console.log(`Initial progress loaded: ${savedProgress}`);
        } catch (error) {
          console.error('Error loading saved progress:', error);
          setScrollProgress(0);
          lastSavedProgressRef.current = 0;
        } finally {
          setInitialProgressLoaded(true);
        }
      } else {
        setInitialProgressLoaded(true); // If no progressDAO or chapterID, consider initial progress loaded
      }
    };

    // Only load initial progress if incognito mode is determined
    if (typeof isIncognitoMode === 'boolean') {
      loadInitialProgress();
    }

  }, [workId, chapterID, progressDAO, isIncognitoMode]);

  useEffect(() => {
    const manageHistory = async () => {
      if (!historyDAO || !workId || currentChapterIndex === undefined || isIncognitoMode) {
        return;
      }

      try {
        const latestEntry = await historyDAO.getLatestEntry();
        const now = new Date().getTime();
        const oneHour = 60 * 60 * 1000;

        if (
          latestEntry &&
          latestEntry.workId === workId &&
          now - latestEntry.date < oneHour
        ) {
          await historyDAO.updateChapterEnd(latestEntry.id, currentChapterIndex, now);
          console.log(`History updated for work ${workId}. End chapter is now ${currentChapterIndex}`);
        } else {
          const newEntry = {
            workId,
            date: now,
            chapter: currentChapterIndex,
            chapterEnd: currentChapterIndex,
          };
          await historyDAO.add(newEntry);
          console.log(`New history entry created for work ${workId}, chapter ${currentChapterIndex}`);
        }
      } catch (error) {
        console.error('Error managing history:', error);
      }
    };

    manageHistory();
  }, [workId, currentChapterIndex, historyDAO, isIncognitoMode]);

  // Function to send commands to the WebView
  const sendWebViewCommand = useCallback((action, payload = {}) => {
    if (webViewRef.current) {
      const message = JSON.stringify({ action, payload });
      webViewRef.current.injectJavaScript(`
        if (window.onMessageFromReactNative) {
          window.onMessageFromReactNative(${message});
        }
        true;
      `);
    }
  }, []);

  // Reset state when chapter changes
  useEffect(() => {
    setScrollProgress(0);
    setPullDistance(0);
    setWebViewReady(false);
    setInitialProgressLoaded(false); // Reset this so it reloads for the new chapter
    setInitialScrollAttempted(false); // Reset scroll attempt status
    lastSavedProgressRef.current = 0;

    if (progressSaveTimeoutRef.current) {
      clearTimeout(progressSaveTimeoutRef.current);
    }
  }, [currentChapterIndex, workId, chapterID]);

  useEffect(() => {
    Animated.timing(fadeAnim, {
      toValue: barsVisible ? 1 : 0,
      duration: 300,
      useNativeDriver: true,
    }).start();
  }, [barsVisible, fadeAnim]);

  const onSliderValueChange = useCallback(
    (value) => {
      setScrollProgress(value);
      sendWebViewCommand('scrollToProgress', { progress: value });
    },
    [sendWebViewCommand],
  );

  const onSliderSlidingComplete = useCallback(
    async (value) => {
      onProgressUpdate?.(value);
      if (!isIncognitoMode) {
        if (progressSaveTimeoutRef.current) clearTimeout(progressSaveTimeoutRef.current);
        // Save immediately on slider complete
        progressDAO.set(workId, chapterID, value);
        lastSavedProgressRef.current = value; // Update last saved reference
      }
    },
    [onProgressUpdate, isIncognitoMode, workId, chapterID, progressDAO]
  );

  const toggleBars = useCallback(() => {
    setBarsVisible(!barsVisible);
  }, [barsVisible]);

  // Handle messages coming from the WebView
  const handleMessage = useCallback(
    (event) => {
      try {
        const data = JSON.parse(event.nativeEvent.data);

        switch (data.type) {
          case 'webview-ready':
            console.log("WebView reported ready.");
            setWebViewReady(true);
            break;
          case 'co3_segments': {
            // 段落提取回传（本页翻译第一步）：
            // items = 段落文本，idxs = 各自在 DOM 里的真实序号（已跳过空段）
            if (pendingSegsRef.current) {
              pendingSegsRef.current({
                items: Array.isArray(data.items) ? data.items : [],
                idxs: Array.isArray(data.idxs) ? data.idxs : [],
              });
            }
            break;
          }
          case 'scroll': {
            const { progress } = data;
            setScrollProgress(progress);
            onProgressUpdate?.(progress);

            // Debounce saving progress
            if (!isIncognitoMode) {
              if (progressSaveTimeoutRef.current) {
                clearTimeout(progressSaveTimeoutRef.current);
              }
              progressSaveTimeoutRef.current = setTimeout(() => {
                // Only save if progress has actually changed significantly
                if (Math.abs(progress - lastSavedProgressRef.current) > 0.01) { // 1% change threshold
                  progressDAO.set(workId, chapterID, progress);
                  lastSavedProgressRef.current = progress;
                  console.log(`Progress saved: ${Math.round(progress * 100)}%`);
                }
              }, PROGRESS_SAVE_DEBOUNCE);
            }
            break;
          }
          case 'tap': {
            toggleBars();
            break;
          }
          case 'pull': {
            if (hasNextChapter) {
              setPullDistance(data.distance);
            }
            break;
          }
          case 'pullEnd': {
            if (hasNextChapter && data.distance > PULL_THRESHOLD) {
              onNextChapter?.();
            }
            setPullDistance(0);
            break;
          }
          case 'log': {
            console.log('WebView Log:', data.message);
            break;
          }
          default:
            console.log('RN: Unknown message type from WebView:', data.type);
        }
      } catch (error) {
        console.error('RN: Error handling message from WebView:', error);
      }
    },
    [
      onProgressUpdate,
      toggleBars,
      hasNextChapter,
      onNextChapter,
      isIncognitoMode,
      workId,
      chapterID,
      progressDAO,
    ]
  );

  // 用户离开本页（返回 / 切章）即标记取消。
  // chapterID 变化会先跑清理函数（视为"离开当前章"），组件卸载同理。
  useEffect(() => {
    translateCancelledRef.current = false;
    return () => {
      translateCancelledRef.current = true;
      // 把跑道让出来：进行中的原生调用结束后不再续发，其它文章立即可用引擎
      try {
        cancelDeviceTranslation();
      } catch {}
    };
  }, [chapterID]);

  const handleTranslate = useCallback(async () => {
    if (!webViewRef.current || translatingRef.current) return;
    translatingRef.current = true;
    setTranslating(true);
    // 抢占跑道：之前没跑完的翻译（本页或别页）到此为止，不再续发新请求
    const myTurn = await takeTranslationTurn();
    const alive = () => isCurrentTurn(myTurn) && !translateCancelledRef.current;
    // 翻译按钮已统一到顶栏（紧邻章节目录按钮）：翻译期间顶栏保持可见，
    // 按钮上的转圈/进度就是状态来源。不再收起底栏——旧实现收底栏是因为
    // 底部按钮会遮正文，现在入口在顶部，不存在这个问题。
    try {
      // 1) 从已渲染的 DOM 取段落：items=文本，idxs=真实 DOM 序号（空段已跳过）
      const seg = await new Promise((resolve) => {
        let settled = false;
        const finish = (v) => {
          if (settled) return;
          settled = true;
          pendingSegsRef.current = null;
          resolve(v);
        };
        pendingSegsRef.current = finish;
        webViewRef.current.injectJavaScript(EXTRACT_SEGS_JS);
        setTimeout(() => finish(null), 4000);
      });
      const texts = seg && Array.isArray(seg.items) ? seg.items : [];
      const idxs = seg && Array.isArray(seg.idxs) ? seg.idxs : [];
      if (!texts.length || idxs.length !== texts.length) {
        Toast.show({
          type: 'error',
          text2: t('reader_translate_no_segments'),
          position: 'bottom',
          bottomOffset: 80,
          visibilityTime: 2000,
        });
        return;
      }

      // 2) 先给每段在下方留出空位（只给有内容的段，否则会凭空多出空行）
      webViewRef.current.injectJavaScript(`${placeholdersJs(idxs)}\ntrue;`);
      setTranslateProgress({ done: 0, total: texts.length });

      // 3) 按当前所选引擎分流：
      //    device(本机 AI) → 逐段流式，token 事件实时写入（边翻边看）
      //    其它(在线/机翻) → 批量请求
      const { getTranslateEngine } = require('../web/translate/settings');
      const engine = await getTranslateEngine();
      const { Hymt } = NativeModules;

      let doneN = 0;
      let failed = 0;

      if (engine === 'device' && Hymt) {
        let initOk = false;
        try {
          initOk = await Hymt.isReady();
          if (!initOk) initOk = await hymtInit(Hymt);
        } catch (e) {
          initOk = false;
        }
        if (!initOk) throw new Error(t('reader_translate_failed'));

        for (let k = 0; k < texts.length; k += 1) {
          // 用户已返回 / 切章 / 被新翻译取代 —— 立即停止，别再往（可能已卸载的）WebView 注入译文，
          // 也不要让后半程的失败被当成"翻译失败"。
          if (!alive()) break;
          const domIdx = idxs[k];
          // 该段开始翻译：占位显示 ⌛（已完成段落不受影响）。
          // 严格串行：本段（含其所有分块）翻完才进入下一段。
          webViewRef.current.injectJavaScript(`${setSegmentPendingJs(domIdx)}\ntrue;`);
          // 长段落切块：每块单独流式翻译，已完成的块作为前缀累积到同一条译文里
          const chunks = splitLongText(texts[k]);
          segmentPrefixRef.current[domIdx] = '';
          let segOk = false;
          for (const chunk of chunks) {
            // 块之间也查代际：被取代就停，不再往原生队列里加活
            if (!alive()) break;
            try {
              // translateStream 的 resolve 值即该块译文；把它累积下来，
              // 下一块的流式输出就会接在这段已经写好的文字后面。
              // 整段不再切块，maxTokens 必须按长度给足，否则长段会被截断（hit_limit）
              // 【7efb671 真机截断反馈】旧公式 len*1.2 对240字越语段只给512 tokens
              // （下限），越语声调字 token 碎片多易撞顶早停（半截在"有个醉"）。改为
              // 按字符数*3给（对齐 deviceTranslate 单段重试口径），上限4096防超长段失控。
              const maxTok = Math.max(512, Math.min(4096, Math.round(String(chunk).length * 3)));
              let part = await streamWithTimeout(
                Hymt.translateStream(chunk, domIdx, maxTok),
              );
              // 质量门禁：本机 2bit 模型实测会吐截断/混入他语/重复垃圾。
              // 坏块用单段接口重试一次，仍坏就放弃该段并移除占位 —— 宁可留原文，
              // 也绝不把垃圾译文显示给用户（fail-closed）。
              if (looksBrokenZh(part, chunk)) {
                diagEvent('hymt_quality', {
                  attempt: -2,
                  in_len: chunk.length,
                  out_len: String(part || '').length,
                  out_tail: String(part || '').slice(-30),
                });
                part = String(
                  (await streamWithTimeout(Hymt.translate(chunk, maxTok))) || '',
                );
                // 截断补救：重试仍被判坏时再用流式整段重译一次（模型采样随机，重跑常补全；
                // 上限仍4096）。仍坏才抛错留空——半截译文绝不当最终译文上屏。
                // 注意：上面流式事件已把半截写进DOM，抛错后 removeTransJs 会清掉节点。
                if (looksBrokenZh(part, chunk)) {
                  diagEvent('hymt_quality', {
                    attempt: -3,
                    in_len: chunk.length,
                    out_len: String(part || '').length,
                    out_tail: String(part || '').slice(-30),
                  });
                  const retry2 = String(
                    (await streamWithTimeout(
                      Hymt.translateStream(chunk, domIdx, maxTok),
                    )) || '',
                  );
                  if (looksBrokenZh(retry2, chunk)) throw new Error('broken translation');
                  part = retry2;
                }
              }
              segmentPrefixRef.current[domIdx] =
                String(segmentPrefixRef.current[domIdx] || '') + String(part || '');
              segOk = true;
              // 把「通过质量门禁的正式译文」写回 DOM：
              // 流式过程中写入的是模型原始输出，门禁重试后的结果才是最终版 ——
              // 不写回来就会把坏译文（截断/混语）留在屏幕上。
              webViewRef.current.injectJavaScript(
                `${updateTransJs(domIdx, segmentPrefixRef.current[domIdx], true)}\ntrue;`,
              );
            } catch (e) {
              segmentPrefixRef.current[domIdx] = '';
              break;
            }
          }
          // 被取代了：本段没跑完也不记失败，直接停（不污染失败数和提示）
          if (!alive()) break;
          if (!segOk) {
            failed += 1;
            webViewRef.current.injectJavaScript(`${removeTransJs(domIdx)}\ntrue;`);
          } else {
            // 本段（含所有分块）全部完成：去掉 pending 样式，⌛/弱化样式 → 正式译文
            webViewRef.current.injectJavaScript(
              `${updateTransJs(domIdx, segmentPrefixRef.current[domIdx] || '', false)}\ntrue;`,
            );
          }
          delete segmentPrefixRef.current[domIdx];
          doneN += 1;
          setTranslateProgress({ done: doneN, total: texts.length });
        }
      } else {
        const { translateTextsSmart } = require('../web/translate/bilingual');
        // 在线逐段写入：去掉「每批 6 段等整批最慢段才写」的干等——某段翻好
        // 立刻写 DOM（updateTransJs），失败段立即收占位（removeTransJs）并
        // 计数；整批抛错时已写入的段保留、其余段收占位后按原失败计数收尾。
        // 引擎侧仍是微软批量整批/逐段并发 3（网络引擎可安全并发），
        // 本地 device 分支串行单跑道不走这里、原样不动。
        const settled = new Set();
        const onOnlineItem = (i, zh) => {
          if (!alive() || settled.has(i)) return;
          settled.add(i);
          const domIdx = idxs[i];
          if (domIdx == null) return;
          if (String(zh || '').trim()) {
            webViewRef.current.injectJavaScript(
              `${updateTransJs(domIdx, zh, false)}\ntrue;`,
            );
          } else {
            failed += 1;
            webViewRef.current.injectJavaScript(`${removeTransJs(domIdx)}\ntrue;`);
          }
          doneN += 1;
          setTranslateProgress({ done: doneN, total: texts.length });
        };
        try {
          await translateTextsSmart(texts, undefined, 'zh-CN', onOnlineItem);
        } catch (e) {
          // 整批抛错（全引擎失败）：未定稿段落一律收占位、计失败；
          // 已定稿段落（含已上屏译文）保留，不回滚成空白。
          if (alive()) {
            texts.forEach((_, i) => {
              if (settled.has(i)) return;
              settled.add(i);
              failed += 1;
              doneN += 1;
              webViewRef.current.injectJavaScript(
                `${removeTransJs(idxs[i])}\ntrue;`,
              );
            });
            setTranslateProgress({ done: doneN, total: texts.length });
          }
        }
      }

      setTranslated(true);
      // 被取代/已离开的不弹失败提示（进行中的是别人的，不要污染当前页）
      if (failed > 0 && alive()) {
        Toast.show({
          type: 'error',
          text2: `${t('reader_translate_done_with_fail')} (${failed})`,
          position: 'bottom',
          bottomOffset: 80,
          visibilityTime: 2500,
        });
      }
    } catch (e) {
      // 用户主动返回 / 切章 / 被取代导致的失败**不算"翻译失败"**（用户实测反馈：
      // 没翻完就退出会弹出"翻译失败"，那是误报）。
      if (!alive()) return;
      Toast.show({
        type: 'error',
        text2: `${t('reader_translate_failed')}: ${e.message}`,
        position: 'bottom',
        bottomOffset: 80,
        visibilityTime: 2500,
      });
    } finally {
      translatingRef.current = false;
      setTranslating(false);
      // 进度清空 -> 底栏自动恢复显示阅读进度
      setTranslateProgress(null);
    }
  }, [t]);

  // 订阅本机流式翻译的 token 事件：每批 token 到达就把对应段落的译文**就地覆盖**，
  // 界面表现为"原文下面边翻边写"。节流已在原生侧做（80ms 一次）。
  useEffect(() => {
    const { Hymt } = NativeModules;
    if (!Hymt) return undefined;
    let emitter = null;
    try {
      emitter = new NativeEventEmitter(Hymt);
    } catch (e) {
      return undefined;
    }
    const sub = emitter.addListener('hymt_token', (evt) => {
      if (!evt || !webViewRef.current) return;
      const idx = typeof evt.index === 'number' ? evt.index : -1;
      if (idx < 0) return;
      // 【关键修复】只更新"正在翻译中"的段：段翻完后我们会 delete 掉它的前缀记录，
      // 此时若有迟到/串段的流式事件到达，必须忽略 —— 否则会用不完整文本覆盖已翻好的内容
      //（真机现象：翻到下一段时，上一段译文突然变短或退回占位）。
      if (!(idx in segmentPrefixRef.current)) return;
      const pfx = segmentPrefixRef.current[idx] || '';
      webViewRef.current.injectJavaScript(
        `${updateTransJs(idx, pfx + String(evt.full || ''), true)}\ntrue;`,
      );
    });
    return () => {
      try {
        sub.remove();
      } catch (e) {
        // 组件卸载时移除失败可忽略
      }
    };
  }, []);

  // 翻译进度提示：页内小胶囊浮层（renderTranslateProgress），由 state 统一驱动。
  // 不再用全局 Toast —— 旧 Toast 是宽 80%、带左侧绿竖条的 success 大框，
  // bottomOffset 80 正好压在底栏滑杆上、还遮正文行（用户截图反馈）。
  // 胶囊独立于工具栏显隐：点正文藏顶/底栏时胶囊保留（否则翻译中看不到进度，
  // 且顶栏翻译按钮的转圈也随顶栏隐藏）；翻译结束 translateProgress 清空即消失。

  const handleForwardButton = useCallback(async () => {
    if (hasNextChapter) {
      if (progressSaveTimeoutRef.current) clearTimeout(progressSaveTimeoutRef.current);
      if (!isIncognitoMode && scrollProgress > 0) {
        progressDAO.set(workId, chapterID, scrollProgress);
        lastSavedProgressRef.current = scrollProgress;
      }
      onNextChapter?.();
    }
  }, [hasNextChapter, onNextChapter, isIncognitoMode, scrollProgress, workId, chapterID, progressDAO]);

  const handleBackButton = useCallback(async () => {
    if (hasPreviousChapter) {
      if (progressSaveTimeoutRef.current) clearTimeout(progressSaveTimeoutRef.current);
      if (!isIncognitoMode && scrollProgress > 0) {
        progressDAO.set(workId, chapterID, scrollProgress);
        lastSavedProgressRef.current = scrollProgress;
      }
      onPreviousChapter?.();
    }
  }, [hasPreviousChapter, onPreviousChapter, isIncognitoMode, scrollProgress, workId, chapterID, progressDAO]);

  const injectedJavaScript = `
    // 【我方 ECH 接入点】外链图片兜底（旧版同款，见下方 wsrv.nl 逻辑）：
    // ── 外链图片兜底：加载失败时改用图片代理（wsrv.nl）重试 ──
    // 用途：文章里引用的站外图常因防盗链（Referer 校验）或被墙而打不开，
    //      由代理服务端去取原图，能绕开 Referer 限制。
    // 【只在加载失败时回退，不做无条件替换】—— 无条件替换会把本来能看的图也弄坏
    // （Photon 那类代理还有白名单：Wikipedia→400、imgur→429，这是当初只留 wsrv.nl 的原因之一）。
    // 安全性：代理请求的 SNI 是 wsrv.nl，不是被墙的原图域名；
    //   AO3 自身域名与已代理过的地址都不动。
    (function () {
      var AO3 = /(^|\\.)archiveofourown\\.org$/;
      // 明显不是图片的扩展名直接跳过（wsrv.nl 支持任意图床、无需白名单，
      // 但没必要对视频/音频/文档白跑一趟）。
      // 【为什么用黑名单而不是白名单】很多图床链接**没有扩展名**
      // （如 pbs.twimg.com/media/xxx?format=jpg），白名单会把它们整批漏掉。
      var NOT_IMG = /\\.(mp4|webm|mkv|mov|mp3|m4a|ogg|wav|flac|pdf|zip|rar|7z|svg)($|[?#])/i;
      /**
       * 图片代理链：按顺序尝试，前一个失败再试下一个。
       *
       * 【当前只放 wsrv.nl】它走 Cloudflare（国内 CF 未墙，只是慢），开源图片代理、
       * **没有图床白名单**（Photon 会拒 Wikipedia/imgur 等）。
       * 之前放过 Photon（i1.wp.com）作备用，但实测它走 Automattic 自己的 CDN
       * （192.0.77.2），国内移动网络**大部分地区 i0/i1/i2 全部被封**，备用价值接近零，
       * 只会多一次无谓请求，因此移除。
       *
       * 保留"链"的结构：将来要换、或要加自建代理（如自己的 CF Worker）只改这一处。
       */
      function proxyChain(u) {
        var out = [];
        try {
          var a = document.createElement('a');
          a.href = u;
          if (a.protocol !== 'http:' && a.protocol !== 'https:') return out;
          if (!a.hostname || AO3.test(a.hostname)) return out;
          if (NOT_IMG.test(a.pathname + a.search)) return out;
          // 走 HTTPS：wsrv.nl 支持，且 HTTPS 下 SNI 只是 wsrv.nl（不暴露原图域名），
          // 而 HTTP 是明文，Host 头与路径都裸奔、也更容易被干扰。
          out.push('https://wsrv.nl/?url=' + encodeURIComponent(u));
        } catch (e) {}
        return out;
      }
      function retry(img) {
        var orig = img.__co3OriginalSrc || img.getAttribute('data-co3-orig') || img.getAttribute('src') || img.src || '';
        if (!orig) return;
        if (!img.__co3OriginalSrc) img.__co3OriginalSrc = orig;
        var current = img.getAttribute('src') || '';
        // 图片站点可能会自行在 src 与 data-src 间切换；只在当前仍是原地址时代理。
        if (current.indexOf('wsrv.nl/') >= 0) return;
        var cands = proxyChain(orig);
        var tried = img.__co3Tried || 0;
        if (tried >= cands.length) return;
        img.__co3Tried = tried + 1;
        img.__co3ProxyUrl = cands[tried];
        img.src = img.__co3ProxyUrl;
      }
      function hook(img) {
        if (!img) return;
        if (!img.__co3OriginalSrc) {
          img.__co3OriginalSrc = img.getAttribute('data-co3-orig') || img.getAttribute('src') || img.getAttribute('data-src') || img.src || '';
        }
        if (img.__co3Proxy) return;
        img.__co3Proxy = 1;
        img.__co3Tried = 0;
        img.addEventListener('error', function () {
          if (img.__co3ProxyUrl && (img.getAttribute('src') || '').indexOf('wsrv.nl/') >= 0) {
            webViewLog('image_proxy_fail host=' + (new URL(img.__co3ProxyUrl)).hostname);
            return;
          }
          retry(img);
        });
        img.addEventListener('load', function () {
          if (img.__co3ProxyUrl && (img.getAttribute('src') || '').indexOf('wsrv.nl/') >= 0) {
            webViewLog('image_proxy_ok host=wsrv.nl');
          }
        });
        if (img.complete && img.naturalWidth === 0) retry(img);
      }
      var list = document.querySelectorAll('img');
      for (var i = 0; i < list.length; i++) hook(list[i]);
      try {
        new MutationObserver(function (muts) {
          for (var m = 0; m < muts.length; m++) {
            var added = muts[m].addedNodes;
            for (var n = 0; n < added.length; n++) {
              var el = added[n];
              if (el.nodeType !== 1) continue;
              if (el.tagName === 'IMG') hook(el);
              else if (el.querySelectorAll) {
                var subs = el.querySelectorAll('img');
                for (var s = 0; s < subs.length; s++) hook(subs[s]);
              }
            }
          }
        }).observe(document.body, { childList: true, subtree: true, attributes: true, attributeFilter: ['src', 'srcset', 'data-src', 'data-original'] });
      } catch (e) {}
    })();
    //Initial scroll. That's not perfect since some CSS element / image might have not loaded yet and you then lose like 5% every times
    //Works fine on only text tho
    const ch = document.body.scrollHeight;
    const sh = window.innerHeight;
    const ms = Math.max(0, ch - sh);
    document.documentElement.scrollTop = ${scrollProgress} * ms;

    // Function to send logs from WebView to React Native
    function webViewLog(message) {
      if (window.ReactNativeWebView) {
        window.ReactNativeWebView.postMessage(JSON.stringify({ type: 'log', message: message }));
      }
    }
    
    // Define a global function that React Native can call
    window.onMessageFromReactNative = (message) => {
      webViewLog('WebView: Received message from RN: ' + JSON.stringify(message));
      switch (message.action) {
        case 'scrollTo':
          // Scroll to a specific position (e.g., 0 for top)
          window.scrollTo(0, message.payload.position);
          webViewLog('WebView: Scrolled to position ' + message.payload.position);
          break;
        case 'scrollToProgress':
          // Scroll based on a progress value (0 to 1)
          const contentHeight = document.body.scrollHeight;
          const scrollViewHeight = window.innerHeight;
          const maxScroll = Math.max(0, contentHeight - scrollViewHeight);
          document.documentElement.scrollTop = message.payload.progress * maxScroll;
          webViewLog('WebView: Scrolled to progress ' + message.payload.progress);
          break;
        // Add more cases for other commands as needed
        default:
          webViewLog('WebView: Unknown command from RN: ' + message.action);
      }
    };

    // Set viewport meta tag for responsiveness
    const meta = document.createElement('meta');
    meta.setAttribute('content', 'width=device-width, initial-scale=1.0, maximum-scale=1.0, user-scalable=no');
    meta.setAttribute('name', 'viewport');
    document.getElementsByTagName('head')[0].appendChild(meta);

    // Apply theme styles
    document.body.style.backgroundColor = '${currentTheme.backgroundColor}';
    document.body.style.color = '${currentTheme.textColor}';
    document.body.style.padding = '20px';
    document.body.style.paddingBottom = '120px';
    ${ jsonSettings && !jsonSettings.allowSelectingText &&
    "document.body.style.webkitUserSelect = 'none'; document.body.style.userSelect = 'none'"
    }
    document.body.style.webkitTapHighlightColor = 'transparent';
    document.querySelectorAll('a').forEach(a => a.style.color = '${currentTheme.primaryColor}');

    // Handle scroll events and send progress to RN
    let scrollTimeout;
    function handleScroll() {
      clearTimeout(scrollTimeout);
      scrollTimeout = setTimeout(() => {
        const contentHeight = document.body.scrollHeight;
        const scrollViewHeight = window.innerHeight;
        const scrollY = window.scrollY;
        const maxScroll = contentHeight - scrollViewHeight;
        const progress = maxScroll > 0 ? Math.min(scrollY / maxScroll, 1) : 0;
        if (window.ReactNativeWebView) {
          window.ReactNativeWebView.postMessage(JSON.stringify({ type: 'scroll', progress }));
        }
      }, 50);
    }
    window.addEventListener('scroll', handleScroll, { passive: true });

    // Handle tap events and send to RN
    document.addEventListener('click', (e) => {
      if (e.target.closest('summary')) return;
      if (!['A', 'BUTTON', 'INPUT'].includes(e.target.tagName)) {
        e.preventDefault();
        if (window.ReactNativeWebView) {
          window.ReactNativeWebView.postMessage(JSON.stringify({ type: 'tap' }));
        }
      }
    });

    // Handle pull-to-refresh/next-chapter gesture
    const PULL_THRESHOLD = ${PULL_THRESHOLD};
    let touchStartY = 0;
    let isPulling = false;
    let currentPullDistance = 0;

    document.addEventListener('touchstart', (e) => {
      touchStartY = e.touches[0].clientY;
      isPulling = false;
      document.body.style.transition = 'none';
    }, { passive: true });

    document.addEventListener('touchmove', (e) => {
      const isAtBottom = window.scrollY + window.innerHeight >= document.body.scrollHeight - 5;
      if (!isAtBottom) return;

      const touchCurrentY = e.touches[0].clientY;
      const deltaY = touchStartY - touchCurrentY;

      if (deltaY > 0) {
        e.preventDefault();
        isPulling = true;
        currentPullDistance = deltaY;
        const elasticDistance = currentPullDistance * 0.4;
        document.body.style.transform = \`translateY(-\${elasticDistance}px)\`;
        if (window.ReactNativeWebView) {
          window.ReactNativeWebView.postMessage(JSON.stringify({ type: 'pull', distance: currentPullDistance }));
        }
      }
    }, { passive: false });

    document.addEventListener('touchend', (e) => {
      if (isPulling) {
        document.body.style.transition = 'transform 0.25s ease-out';
        document.body.style.transform = 'translateY(0px)';
        if (window.ReactNativeWebView) {
          window.ReactNativeWebView.postMessage(JSON.stringify({ type: 'pullEnd', distance: currentPullDistance }));
        }
      }
      isPulling = false;
      currentPullDistance = 0;
    });

    // Indicate that initial JavaScript has been injected and WebView is ready for commands
    webViewLog('WebView: Injected JavaScript loaded and ready.');
    true;
  `;

  const renderTopBar = () => (
    <Animated.View
      style={[
        styles.topBar,
        {
          backgroundColor: `${currentTheme.backgroundColor}E6`,
          opacity: fadeAnim,
        },
      ]}
      pointerEvents={barsVisible ? 'auto' : 'none'}
    >
      <View style={styles.titleContainer}>
        <TouchableOpacity style={styles.backTouchable} onPress={onBack}>
          <Icon
            name="arrow-back"
            size={24}
            style={[styles.backButton, { color: currentTheme.textColor }]}
            color={currentTheme.textColor}
          />
        </TouchableOpacity>
        <View style={styles.titleTextContainer}>
          <Text
            style={[styles.workTitle, { color: currentTheme.textColor }]}
            numberOfLines={1}
          >
            {workTitle}
          </Text>
          <Text
            style={[
              styles.chapterTitle,
              { color: currentTheme.secondaryTextColor },
            ]}
            numberOfLines={1}
          >
            {chapterTitle}
          </Text>
        </View>
        {isIncognitoMode && (
          <Text
            style={[
              styles.incognitoIndicator,
              { color: currentTheme.primaryColor },
            ]}
          >
            {t('reader_incognito_mode')}
          </Text>
        )}
        {/* 顶栏按钮组：章节目录 + 翻译 —— 同位置、同热区、同显隐（跟顶栏走） */}
        {!!chapterList?.length && (
          <TouchableOpacity
            style={styles.topBarButton}
            onPress={() => setChaptersVisible(true)}
            accessibilityLabel={t('reader_chapters')}
            accessibilityHint={t('reader_chapters_hint')}
          >
            <Icon name="list" size={24} color={currentTheme.textColor} />
          </TouchableOpacity>
        )}
        <TouchableOpacity
          style={[styles.topBarButton, translating ? styles.topBarButtonDisabled : null]}
          onPress={handleTranslate}
          disabled={translating}
          accessibilityLabel={
            translating
              ? `${t('reader_translate_progress')}${translateProgress ? ` ${translateProgress.done}/${translateProgress.total}` : ''}`
              : translated
                ? t('reader_translate_done')
                : t('reader_translate')
          }
          accessibilityHint={t('reader_translate_hint')}
        >
          {translating ? (
            <ActivityIndicator size="small" color={currentTheme.primaryColor} />
          ) : (
            <Icon
              name="translate"
              size={24}
              color={translated ? currentTheme.primaryColor : currentTheme.textColor}
            />
          )}
        </TouchableOpacity>
      </View>
    </Animated.View>
  );

  const renderBottomBar = () => (
    <Animated.View
      style={[styles.bottomBar, { opacity: fadeAnim }]}
      pointerEvents={barsVisible ? 'auto' : 'none'}
    >
      {hasPreviousChapter && (
        <TouchableOpacity
          style={[
            styles.navButton,
            { backgroundColor: currentTheme.cardBackground },
          ]}
          onPress={handleBackButton}
        >
          <Icon name="chevron-left" size={24} color={currentTheme.iconColor} />
        </TouchableOpacity>
      )}

      <View
        style={[
          styles.progressContainer,
          {
            backgroundColor: currentTheme.cardBackground,
            marginLeft: hasPreviousChapter ? 15 : 0,
            marginRight: hasNextChapter ? 15 : 0,
          },
        ]}
      >
        <View style={styles.progressInfo}>
          <Text style={[styles.progressText, { color: currentTheme.textColor }]}>
            {Math.round(scrollProgress * 100)}%
          </Text>
          <Text
            style={[
              styles.chapterInfo,
              { color: currentTheme.secondaryTextColor },
            ]}
          >
            {currentChapterIndex + 1} / {totalChapters}
          </Text>
        </View>
        <Slider
          style={styles.slider}
          minimumValue={0}
          maximumValue={1}
          value={scrollProgress}
          onValueChange={onSliderValueChange}
          onSlidingComplete={onSliderSlidingComplete}
          minimumTrackTintColor={currentTheme.primaryColor}
          maximumTrackTintColor={currentTheme.inputBackground}
          thumbTintColor={currentTheme.primaryColor}
        />
      </View>

      {hasNextChapter && (
        <TouchableOpacity
          style={[
            styles.navButton,
            { backgroundColor: currentTheme.cardBackground },
          ]}
          onPress={handleForwardButton}
        >
          <Icon name="chevron-right" size={24} color={currentTheme.iconColor} />
        </TouchableOpacity>
      )}
      {/* 本页翻译：点击后才开始翻，原文保留、译文逐段追加在下方 */}
      {/* 翻译入口已统一到顶栏（紧邻章节目录按钮），底部不再保留第二套入口，
          避免两处状态不一致；翻译逻辑 handleTranslate 未变。 */}
    </Animated.View>
  );

  const renderCommentsButton = () => (
    <Animated.View style={{opacity: fadeAnim}} pointerEvents={barsVisible ? 'auto' : 'none'}>
      <TouchableOpacity
        style={[
          styles.floatingButton,
          { backgroundColor: currentTheme.cardBackground },
        ]}
        onPress={() => setCommentsVisible(true)}
      >
        <Icon name="comment" size={30} color={currentTheme.iconColor} />
      </TouchableOpacity>
    </Animated.View>
  );

  // 翻译进度胶囊：贴底栏上方居中，左右留边距，不与底栏滑杆/正文主行重叠。
  // bottom 与底栏顶部对齐计算：底栏 paddingBottom(20) + progressContainer 高 60 + 间隙 8。
  // pointerEvents=none，不挡点正文唤出工具栏；不跟 fadeAnim 走（翻译中常驻可见）。
  const renderTranslateProgress = () => {
    if (!translateProgress || !translateProgress.total) return null;
    const pct = Math.min(
      1,
      Math.max(0, translateProgress.done / translateProgress.total),
    );
    return (
      <View style={styles.translateProgressCapsule} pointerEvents="none">
        <ActivityIndicator size="small" color={currentTheme.primaryColor} />
        <Text
          style={[styles.translateProgressText, { color: currentTheme.textColor }]}
          numberOfLines={1}
        >
          {`${t('reader_translate_progress')} ${translateProgress.done}/${translateProgress.total}`}
        </Text>
        <View
          style={[
            styles.translateProgressTrack,
            { backgroundColor: currentTheme.inputBackground },
          ]}
        >
          <View
            style={[
              styles.translateProgressFill,
              {
                backgroundColor: currentTheme.primaryColor,
                width: `${Math.round(pct * 100)}%`,
              },
            ]}
          />
        </View>
      </View>
    );
  };

  const renderPullIndicator = () => {
    if (!hasNextChapter || pullDistance <= 0) return null;

    const progress = Math.min(pullDistance / PULL_THRESHOLD, 1);
    const opacity = Math.min(1, pullDistance / (PULL_THRESHOLD * 0.5));

    return (
      <View style={[styles.pullContainer, { opacity }]} pointerEvents="none">
        <PullIndicator progress={progress} theme={currentTheme} />
        <Text style={[styles.pullText, { color: currentTheme.textColor }]}>
          {progress < 1
            ? t('reader_pull_up_next')
            : t('reader_release_next')}
        </Text>
      </View>
    );
  };

  return (
    <GestureHandlerRootView style={styles.root}>
      <View
        style={[
          styles.container,
          { backgroundColor: currentTheme.backgroundColor },
        ]}
      >
        <StatusBar
          barStyle={currentTheme.name === 'light' ? 'dark-content' : 'light-content'}
          backgroundColor={currentTheme.backgroundColor}
        />

        <WebView
          ref={webViewRef}
          originWhitelist={['*']}
          allowFileAccess={true}
          source={{ html: modifiedHtmlContent || `<p>${t('reader_error_fallback')}</p>` }}
          style={styles.webView}
          injectedJavaScript={injectedJavaScript}
          onMessage={handleMessage}
          showsVerticalScrollIndicator={false}
          bounces={false}
          overScrollMode="never"
          onOpenWindow={ (syntheticEvent) => {
            const { nativeEvent } = syntheticEvent;
            const { targetUrl } = nativeEvent
            // 【我方 ECH 接入点】章节内链统一走应用内 ECH 浏览器，
            // 受保护域绝不交给系统浏览器（明文 SNI 泄漏）。
            openEchBrowser(targetUrl);
          }}
          onShouldStartLoadWithRequest={(req) => {
            const url = req.url ?? '';
            if (url === 'about:blank' || url.startsWith('about:blank#')) return true;
            if (url.startsWith('http://') || url.startsWith('https://')) {
              openEchBrowser(url).catch((e) => {
                Toast.show({
                  type: "error",
                  text1: t('reader_error_opening_link'),
                  text2: e.message
                });
              });
            }
            return false;
          }}
        />
        {renderPullIndicator()}
        {renderTopBar()}
        {renderBottomBar()}
        {renderTranslateProgress()}
        {renderCommentsButton()}

        <Modal
          transparent={false}
          visible={commentsVisible}
          onRequestClose={() => setCommentsVisible(false)}
        >
          <CommentsScreen
            setCommentsVisible={setCommentsVisible} currentTheme={currentTheme} singleChapter={totalChapters<2}
            workOrChapterId={chapterID || workId} chapterDAO={chapterDAO} historyDAO={historyDAO} kudoHistoryDAO={kudoHistoryDAO}
            libraryDAO={libraryDAO} progressDAO={progressDAO} setScreens={setScreens} settingsDAO={settingsDAO} workDAO={workDAO}
          />
        </Modal>

        <Modal
          transparent
          visible={chaptersVisible}
          animationType="fade"
          onRequestClose={() => setChaptersVisible(false)}
        >
          <TouchableOpacity
            style={styles.chapterListOverlay}
            activeOpacity={1}
            onPress={() => setChaptersVisible(false)}
          >
            <TouchableOpacity
              style={[
                styles.chapterListSheet,
                { backgroundColor: currentTheme.cardBackground },
              ]}
              activeOpacity={1}
              onPress={() => {}}
            >
              <View style={styles.chapterListHeader}>
                <Text
                  style={[styles.chapterListHeaderText, { color: currentTheme.textColor }]}
                  numberOfLines={1}
                >
                  {t('reader_chapters')}
                </Text>
                <TouchableOpacity
                  style={styles.topBarButton}
                  onPress={() => setChaptersVisible(false)}
                  accessibilityLabel={t('common_close')}
                >
                  <Icon name="close" size={24} color={currentTheme.textColor} />
                </TouchableOpacity>
              </View>
              <FlatList
                data={chapterList || []}
                keyExtractor={(item, idx) => `${item.id ?? idx}`}
                initialScrollIndex={
                  currentChapterIndex > 0
                    ? Math.max(0, currentChapterIndex - 2)
                    : 0
                }
                getItemLayout={(_, idx) => ({
                  length: 52,
                  offset: 52 * idx,
                  index: idx,
                })}
                renderItem={({ item, index }) => {
                  const isCurrent = index === currentChapterIndex;
                  return (
                    <TouchableOpacity
                      style={styles.chapterListItem}
                      onPress={() => {
                        setChaptersVisible(false);
                        if (!isCurrent) onSelectChapter?.(index);
                      }}
                    >
                      <Text
                        style={[
                          styles.chapterListItemText,
                          {
                            color: isCurrent
                              ? currentTheme.primaryColor
                              : currentTheme.textColor,
                          },
                        ]}
                        numberOfLines={1}
                      >
                        {item.title || item.name || `${index + 1}`}
                      </Text>
                      {isCurrent && (
                        <Icon
                          name="check"
                          size={20}
                          color={currentTheme.primaryColor}
                        />
                      )}
                    </TouchableOpacity>
                  );
                }}
              />
            </TouchableOpacity>
          </TouchableOpacity>
        </Modal>
      </View>
    </GestureHandlerRootView>
  );
};

const styles = StyleSheet.create({
  root: {
    flex: 1,
  },
  container: {
    flex: 1,
  },
  webView: {
    flex: 1,
    backgroundColor: 'transparent',
  },
  topBar: {
    position: 'absolute',
    top: 0,
    left: 0,
    right: 0,
    paddingTop: Platform.OS === 'ios' ? 50 : 20,
    paddingBottom: 10,
    paddingHorizontal: 20,
    borderBottomWidth: 1,
    borderBottomColor: 'rgba(0,0,0,0.1)',
  },
  titleContainer: {
    alignItems: 'center',
    textAlignVertical: 'center',
    flexDirection: 'row',
    flex: 1,
  },
  workTitle: {
    fontSize: 18,
    fontWeight: 'bold',
  },
  chapterTitle: {
    fontSize: 14,
    marginTop: 2,
  },
  incognitoIndicator: {
    fontSize: 12,
    marginTop: 4,
    fontWeight: '500',
  },
  bottomBar: {
    position: 'absolute',
    bottom: 0,
    left: 0,
    right: 0,
    paddingBottom: Platform.OS === 'ios' ? 30 : 20,
    paddingTop: 15,
    paddingHorizontal: 20,
    flexDirection: 'row',
    alignItems: 'center',
    backgroundColor: 'rgba(0,0,0,0)',
  },
  navButton: {
    width: 44,
    height: 44,
    borderRadius: 22,
    justifyContent: 'center',
    alignItems: 'center',
    shadowColor: '#000',
    shadowOffset: { width: 0, height: 1 },
    shadowOpacity: 0.2,
    shadowRadius: 2,
    elevation: 3,
  },
  floatingButton: {
    position: 'absolute',
    width: 50,
    height: 50,
    bottom: 90,
    right: 20,
    borderRadius: 15,
    justifyContent: 'center',
    alignItems: 'center',
    shadowColor: '#000',
    shadowOffset: { width: 0, height: 1 },
    shadowOpacity: 0.2,
    shadowRadius: 2,
    elevation: 3,
  },
  progressContainer: {
    flex: 1,
    height: 60,
    borderRadius: 30,
    paddingHorizontal: 20,
    justifyContent: 'center',
    shadowColor: '#000',
    shadowOffset: { width: 0, height: 1 },
    shadowOpacity: 0.2,
    shadowRadius: 2,
    elevation: 3,
  },
  progressInfo: {
    flexDirection: 'row',
    justifyContent: 'space-between',
    alignItems: 'center',
    marginBottom: 6,
  },
  progressText: {
    fontSize: 14,
    fontWeight: '600',
  },
  translateProgressCapsule: {
    position: 'absolute',
    bottom: Platform.OS === 'ios' ? 98 : 88,
    alignSelf: 'center',
    flexDirection: 'row',
    alignItems: 'center',
    gap: 8,
    paddingHorizontal: 14,
    paddingVertical: 7,
    borderRadius: 999,
    backgroundColor: 'rgba(255,255,255,0.92)',
    shadowColor: '#000',
    shadowOffset: { width: 0, height: 1 },
    shadowOpacity: 0.18,
    shadowRadius: 3,
    elevation: 4,
  },
  translateProgressText: {
    fontSize: 13,
    fontWeight: '600',
  },
  translateProgressTrack: {
    width: 56,
    height: 4,
    borderRadius: 2,
    overflow: 'hidden',
  },
  translateProgressFill: {
    height: '100%',
    borderRadius: 2,
  },
  chapterInfo: {
    fontSize: 12,
  },
  slider: {
    width: '100%',
    height: 20,
  },
  pullContainer: {
    position: 'absolute',
    bottom: 0,
    left: 0,
    right: 0,
    height: 120,
    justifyContent: 'center',
    alignItems: 'center',
  },
  pullIndicatorContainer: {
    width: 60,
    height: 60,
    alignItems: 'center',
    justifyContent: 'center',
  },
  pullIndicatorIcon: {
    position: 'absolute',
  },
  pullText: {
    marginTop: 8,
    fontSize: 14,
    fontWeight: '500',
  },
  backTouchable: {
    paddingLeft: 4,
    paddingRight: 16,
  },
  titleTextContainer: {
    flex: 1,
  },
  topBarButton: {
    width: 44,
    height: 44,
    justifyContent: 'center',
    alignItems: 'center',
  },
  topBarButtonDisabled: {
    opacity: 0.5,
  },
  chapterListOverlay: {
    flex: 1,
    backgroundColor: 'rgba(0,0,0,0.5)',
    justifyContent: 'flex-end',
  },
  chapterListSheet: {
    maxHeight: '70%',
    borderTopLeftRadius: 16,
    borderTopRightRadius: 16,
    paddingHorizontal: 8,
    paddingBottom: 12,
  },
  chapterListHeader: {
    flexDirection: 'row',
    alignItems: 'center',
    justifyContent: 'space-between',
    paddingHorizontal: 12,
    paddingVertical: 8,
  },
  chapterListHeaderText: {
    fontSize: 16,
    fontWeight: '600',
  },
  chapterListItem: {
    height: 52,
    flexDirection: 'row',
    alignItems: 'center',
    justifyContent: 'space-between',
    paddingHorizontal: 16,
  },
  chapterListItemText: {
    fontSize: 15,
    flex: 1,
  },
});

export default ChapterReader;
