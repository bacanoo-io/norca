/**
 * Copyright (c) HashiCorp, Inc.
 * Modifications Copyright (c) 2026 Norca contributors
 * SPDX-License-Identifier: MPL-2.0
 */

const ANSI_UI_GRAY_400 = '\x1b[38;2;142;150;163m';

import { base64DecodeBytes, base64EncodeString } from 'nomad-ui/utils/encode';

export const HEARTBEAT_INTERVAL = 10000; // ten seconds

export default class ExecSocketXtermAdapter {
  constructor(terminal, socket, token) {
    this.terminal = terminal;
    this.socket = socket;
    this.token = token;

    socket.onopen = () => {
      this.sendWsHandshake();
      this.sendTtySize();
      this.startHeartbeat();

      terminal.onData((data) => {
        this.handleData(data);
      });
    };

    socket.onmessage = (e) => {
      let json = JSON.parse(e.data);

      // stderr messages will not be produced as the socket is opened with the tty flag
      if (json.stdout && json.stdout.data) {
        // A character can be split over two messages: the terminal gets the
        // bytes, and joins them.
        terminal.write(base64DecodeBytes(json.stdout.data));
      }
    };

    socket.onclose = (event) => {
      this.stopHeartbeat();
      this.terminal.writeln('');
      this.terminal.write(ANSI_UI_GRAY_400);
      this.terminal.writeln('The connection has closed.');
      // Why the agent has ended the session, or refused it. A reason can have
      // a name from a job in it, so no control characters go to the terminal.
      if (event?.reason) {
        this.terminal.writeln(
          // eslint-disable-next-line no-control-regex
          event.reason.replace(/[\x00-\x1f\x7f-\x9f]/g, ' ')
        );
      }
      // Issue to add interpretation of close events: https://github.com/hashicorp/nomad/issues/7464
    };

    terminal.resized = () => {
      this.sendTtySize();
    };
  }

  sendTtySize() {
    this.socket.send(
      JSON.stringify({
        tty_size: { width: this.terminal.cols, height: this.terminal.rows },
      })
    );
  }

  sendWsHandshake() {
    this.socket.send(
      JSON.stringify({ version: 1, auth_token: this.token || '' })
    );
  }

  startHeartbeat() {
    this.heartbeatTimer = setInterval(() => {
      this.socket.send(JSON.stringify({}));
    }, HEARTBEAT_INTERVAL);
  }

  stopHeartbeat() {
    clearInterval(this.heartbeatTimer);
  }

  handleData(data) {
    this.socket.send(
      JSON.stringify({ stdin: { data: base64EncodeString(data) } })
    );
  }
}
