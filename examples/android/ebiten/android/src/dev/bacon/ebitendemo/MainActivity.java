package dev.bacon.ebitendemo;

import android.app.Activity;
import android.content.Context;
import android.os.Bundle;
import android.util.Log;

import dev.bacon.ebitendemo.mobile.EbitenView;
import go.Seq;

// The game's activity: the whole screen is the EbitenView of the AAR that
// ebitenmobile bind made.
public class MainActivity extends Activity {
    private static final String TAG = "EbitenDemo";
    private EbitenView view;

    // GameView tells about errors of the game's Update, which would
    // otherwise end the game without a word.
    static class GameView extends EbitenView {
        GameView(Context context) {
            super(context);
        }

        @Override
        protected void onErrorOnGameUpdate(Exception e) {
            Log.e(TAG, "the game stopped", e);
            super.onErrorOnGameUpdate(e);
        }
    }

    @Override
    protected void onCreate(Bundle state) {
        super.onCreate(state);
        Seq.setContext(getApplicationContext());
        view = new GameView(this);
        setContentView(view);
        Log.i(TAG, "onCreate");
    }

    @Override
    protected void onPause() {
        super.onPause();
        view.suspendGame();
    }

    @Override
    protected void onResume() {
        super.onResume();
        view.resumeGame();
    }
}
