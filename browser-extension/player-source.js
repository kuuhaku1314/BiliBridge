(() => {
  const sources = new Map();
  const sourceInfo = new WeakMap();
  const bufferInfo = new WeakMap();

  function infoFor(source) {
    let info = sourceInfo.get(source);
    if (!info) {
      info = {codec: 0};
      sourceInfo.set(source, info);
    }
    return info;
  }

  function rememberCodec(info, type) {
    const match = /\b(avc[13]|hev1|hvc1|av01)\./i.exec(type);
    if (!match) return;
    const codec = match[1].toLowerCase();
    info.codec = codec.startsWith("avc") ? 7 : codec === "av01" ? 13 : 12;
  }

  const createObjectURL = URL.createObjectURL;
  URL.createObjectURL = function (object) {
    const url = createObjectURL.apply(this, arguments);
    if (object instanceof MediaSource) {
      // A tab can switch videos repeatedly. Retain the codec, not the media buffers.
      sources.set(url, infoFor(object));
      if (sources.size > 16) sources.delete(sources.keys().next().value);
    }
    return url;
  };

  const addSourceBuffer = MediaSource.prototype.addSourceBuffer;
  MediaSource.prototype.addSourceBuffer = function (type) {
    const buffer = addSourceBuffer.apply(this, arguments);
    const info = infoFor(this);
    bufferInfo.set(buffer, info);
    rememberCodec(info, type);
    return buffer;
  };

  const changeType = SourceBuffer.prototype.changeType;
  if (changeType) {
    SourceBuffer.prototype.changeType = function (type) {
      const result = changeType.apply(this, arguments);
      const info = bufferInfo.get(this);
      if (info) rememberCodec(info, type);
      return result;
    };
  }

  document.addEventListener("bilibridge-read-source", event => {
    const video = event.target;
    if (!(video instanceof HTMLVideoElement)) return;
    let quality;
    try {
      if (location.hostname === "live.bilibili.com") {
        quality = Number.parseInt(window.livePlayer?.getPlayerInfo?.()?.quality, 10);
      } else {
        const selected = window.player?.getQulity?.() ?? window.player?.getQuality?.();
        quality = selected?.realQ || selected?.nowQ || selected;
      }
    } catch {
      // The visible quality menu is also available to the content script.
    }
    video.dispatchEvent(new CustomEvent("bilibridge-source", {detail: {
      quality: Number(quality) || 0,
      codec: sources.get(video.currentSrc)?.codec || 0
    }}));
  }, true);
})();
