/**
 * Copyright (c) HashiCorp, Inc.
 * SPDX-License-Identifier: MPL-2.0
 */

import base64js from 'base64-js';
import TextDecoder from 'nomad-ui/utils/classes/text-decoder';

/**
 *
 * @param {string} chunk
 * Chunk is an undelimited string of valid JSON objects as returned by a streaming endpoint.
 * Each JSON object in a chunk contains two properties:
 *   Offset {number} The index from the beginning of the stream at which this JSON object starts
 *   Data {string} A base64 encoded string representing the contents of the stream this JSON
 *                 object represents.
 * @param {TextDecoder} [decoder]
 * The client cuts the frames by size, so a character can begin in one frame and end in the
 * next one. A stream that comes in several chunks gives the same decoder with each of them:
 * it keeps the first part of a character for the next chunk.
 */
export function decode(chunk, decoder) {
  const lines = chunk.replace(/\}\{/g, '}\n{').split('\n').without('');
  const frames = lines
    .map((line) => JSON.parse(line))
    .filter((frame) => frame.Data);

  if (frames.length) {
    const bytes = frames.map((frame) => base64js.toByteArray(frame.Data));
    const text = decoder || new TextDecoder();
    return {
      offset: frames[frames.length - 1].Offset,
      message: bytes
        .map((part, i) => {
          const isLast = !decoder && i === bytes.length - 1;
          return text.decode(part, { stream: !isLast });
        })
        .join(''),
    };
  }

  return {};
}
