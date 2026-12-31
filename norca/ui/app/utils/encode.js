/**
 * Copyright (c) HashiCorp, Inc.
 * SPDX-License-Identifier: MPL-2.0
 */

import base64js from 'base64-js';
import { TextEncoderLite } from 'text-encoder-lite';

export { base64EncodeString, base64DecodeBytes };

function base64EncodeString(string) {
  if (!string) {
    string = '';
  }

  const encoded = new TextEncoderLite('utf-8').encode(string);
  return base64js.fromByteArray(encoded);
}

function base64DecodeBytes(b64String) {
  return base64js.toByteArray(b64String || '');
}
