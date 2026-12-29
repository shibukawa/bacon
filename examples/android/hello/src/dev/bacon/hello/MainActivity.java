package dev.bacon.hello;

import android.app.Activity;
import android.os.Build;
import android.os.Bundle;
import android.util.Log;
import android.view.Gravity;
import android.widget.Button;
import android.widget.LinearLayout;
import android.widget.TextView;

// A screen with a counter, without resources: the views are made in code.
public class MainActivity extends Activity {
    private static final String TAG = "BaconHello";
    private int count;

    @Override
    protected void onCreate(Bundle state) {
        super.onCreate(state);
        Log.i(TAG, "onCreate: Android " + Build.VERSION.RELEASE + " (API " + Build.VERSION.SDK_INT + "), "
                + Build.SUPPORTED_ABIS[0]);

        TextView label = new TextView(this);
        label.setTextSize(32);
        label.setGravity(Gravity.CENTER);
        label.setText("Hello, bacon!");

        Button button = new Button(this);
        button.setText("Tap me");
        button.setOnClickListener(v -> {
            count++;
            label.setText("Tapped " + count + (count == 1 ? " time" : " times"));
            Log.d(TAG, "tapped: " + count);
        });

        LinearLayout layout = new LinearLayout(this);
        layout.setOrientation(LinearLayout.VERTICAL);
        layout.setGravity(Gravity.CENTER);
        layout.addView(label);
        layout.addView(button);
        setContentView(layout);
    }

    @Override
    protected void onResume() {
        super.onResume();
        Log.i(TAG, "onResume");
    }

    @Override
    protected void onPause() {
        Log.i(TAG, "onPause");
        super.onPause();
    }
}
