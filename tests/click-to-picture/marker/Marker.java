package dev.deviceslot.marker;

import android.app.Activity;
import android.content.Context;
import android.graphics.Canvas;
import android.graphics.Color;
import android.graphics.Paint;
import android.os.Bundle;
import android.util.Log;
import android.view.MotionEvent;
import android.view.View;
import android.view.WindowInsets;
import android.view.WindowManager;

/**
 * A page of still rows under one block of colour. A press changes the block to
 * the next colour at once and changes nothing else; a drag scrolls the rows.
 * Nothing moves by itself, so every picture after a press comes from the press.
 */
public final class Marker extends Activity {
    static final String TAG = "C2P";

    @Override
    protected void onCreate(Bundle state) {
        super.onCreate(state);
        getWindow().addFlags(WindowManager.LayoutParams.FLAG_KEEP_SCREEN_ON);
        setContentView(new Page(this));
    }

    @Override
    public void onWindowFocusChanged(boolean focused) {
        super.onWindowFocusChanged(focused);
        if (focused && android.os.Build.VERSION.SDK_INT >= 30) {
            getWindow().getInsetsController().hide(WindowInsets.Type.systemBars());
        }
    }

    static final class Page extends View {
        /** The order that the driver and the display probe expect. */
        static final int[] COLOURS = {0xffd02020, 0xff20a020, 0xff2040d0, 0xffd0c020};

        private final Paint paint = new Paint(Paint.ANTI_ALIAS_FLAG);
        private int presses;
        private int drawn;
        private float scroll;
        private float lastY;

        Page(Context c) {
            super(c);
        }

        @Override
        public boolean onTouchEvent(MotionEvent e) {
            switch (e.getActionMasked()) {
                case MotionEvent.ACTION_DOWN:
                    presses++;
                    lastY = e.getY();
                    // eventTime is when the event was injected, in uptime milliseconds.
                    Log.i(TAG, "press " + presses + " event_us " + e.getEventTime() * 1000 + " seen_us " + System.nanoTime() / 1000);
                    invalidate();
                    return true;
                case MotionEvent.ACTION_MOVE:
                    scroll += e.getY() - lastY;
                    lastY = e.getY();
                    invalidate();
                    return true;
                default:
                    return true;
            }
        }

        @Override
        protected void onDraw(Canvas c) {
            int w = getWidth(), h = getHeight(), top = h / 3, row = h / 14;
            c.drawColor(Color.WHITE);
            paint.setTextSize(row * 0.36f);
            float shift = ((scroll % (row * 100)) + row * 100) % (row * 100);
            for (int i = 0; i < 116; i++) {
                float y = top + shift + (i - 100) * row;
                if (y < top - row || y > h) {
                    continue;
                }
                int n = ((100 - i) % 100 + 100) % 100;
                paint.setColor(n % 2 == 0 ? 0xfff2f4f7 : 0xffffffff);
                c.drawRect(0, y, w, y + row, paint);
                paint.setColor(Color.HSVToColor(new float[] {n * 37 % 360, 0.45f, 0.8f}));
                c.drawCircle(row * 0.7f, y + row / 2f, row * 0.3f, paint);
                paint.setColor(0xff20242c);
                c.drawText("Row " + n + ", a line of text to encode", row * 1.3f, y + row * 0.62f, paint);
            }
            paint.setColor(COLOURS[presses % COLOURS.length]);
            c.drawRect(0, 0, w, top, paint);
            if (drawn != presses) {
                drawn = presses;
                Log.i(TAG, "draw " + presses + " at_us " + System.nanoTime() / 1000);
            }
        }
    }
}
