function createActionQueue() {
  const pending = [];
  let running = false;

  function drain() {
    if (running || pending.length === 0) {
      return;
    }
    running = true;
    const item = pending.shift();
    Promise.resolve()
      .then(item.run)
      .then(
        (value) => {
          running = false;
          item.resolve(value);
          drain();
        },
        (error) => {
          running = false;
          item.reject(error);
          drain();
        },
      );
  }

  function enqueue(run) {
    return new Promise((resolve, reject) => {
      pending.push({ run, resolve, reject });
      drain();
    });
  }

  enqueue.clear = function clear() {
    while (pending.length > 0) {
      const item = pending.shift();
      item.resolve(undefined);
    }
  };

  return enqueue;
}

module.exports = { createActionQueue };
