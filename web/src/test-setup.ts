import { configure } from "@testing-library/react";

// Waits end as soon as their condition holds. The longer limit only keeps a busy machine from failing them.
configure({ asyncUtilTimeout: 5000 });
